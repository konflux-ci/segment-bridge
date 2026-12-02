#!/usr/bin/env bash
# Sourceable aggregate pagination and NDJSON serialization. Source sumo-http.sh
# and sumo-search.sh first. The caller owns limits and private output files.

valid_record_page() {
  response_jq -e '
      ((.warning == null) or (.warning | type == "string")) and
      (.records | type == "array") and
      all(.records[];
        (.map | type == "object") and
        (.map | keys == ["cli_token_issuances", "cluster_id"]) and
        ((.map.cluster_id | type == "string") and (.map.cluster_id | length > 0)) and
        ((.map.cli_token_issuances | type == "string") and
         (.map.cli_token_issuances | test("^(0|[1-9][0-9]*)$")))
      )
    ' >/dev/null
}

append_record_page() {
  local expected_count="$1" extracted_records encoded pair_json cluster_json count
  local -a records=()
  if ! extracted_records=$(response_jq -r '.records[] | [.map.cluster_id, .map.cli_token_issuances] | @json | @base64'); then
    error "could not extract aggregate records page"
    return 1
  fi
  if [[ -n "$extracted_records" ]]; then
    mapfile -t records <<< "$extracted_records"
  fi
  ((${#records[@]} == expected_count)) || {
    error "aggregate record extraction did not match the validated page count"
    return 1
  }
  for encoded in "${records[@]}"; do
    pair_json=$(jq -Rr '@base64d' <<< "$encoded" 2>/dev/null) || {
      error "could not decode an aggregate record"
      return 1
    }
    cluster_json=$(jq -ec '.[0] | strings' <<< "$pair_json" 2>/dev/null) || {
      error "aggregate record did not contain a cluster identifier"
      return 1
    }
    count=$(jq -er '.[1] | strings' <<< "$pair_json" 2>/dev/null) || {
      error "aggregate record did not contain a count"
      return 1
    }
    jq -nc \
      --argjson cluster_id "$cluster_json" \
      --arg window_start "$START" \
      --arg window_end "$END" \
      --arg count "$count" \
      '{cluster_id:$cluster_id, window_start:$window_start, window_end:$window_end, count:$count}' \
      >> "$AGGREGATE_RECORDS_FILE" 2>/dev/null || {
      error "could not serialize an aggregate record"
      return 1
    }
  done
}

fetch_records() {
  local offset=0 page=0 records_in_page page_warning url
  while ((offset < 10#$JOB_RECORD_COUNT)); do
    page=$((page + 1))
    ((page <= MAX_RECORD_PAGES)) || {
      error "aggregate result exceeded the maximum page count"
      return 1
    }
    url="$SUMO_API_BASE/v2/search/jobs/$JOB_ID/records?offset=$offset&limit=$SUMO_RECORDS_PAGE_SIZE"
    if ! http_request GET "$url" "aggregate records page"; then
      return 1
    fi
    http_status_ok "aggregate records page" 200 || return 1
    if ! valid_record_page; then
      error "aggregate records page had an invalid response or malformed count"
      return 1
    fi
    page_warning=$(response_jq -r '((.warning != null) and (.warning != ""))') || {
      error "could not read aggregate records page warning"
      return 1
    }
    if [[ "$page_warning" == true ]]; then
      # Shared warning state belongs to the search lifecycle.
      # shellcheck disable=SC2034
      WARNING_SEEN=true
      error "aggregate records page reported a warning; refusing potentially incomplete results"
      return 1
    fi
    records_in_page=$(response_jq -r '.records | length') || {
      error "could not read aggregate records page length"
      return 1
    }
    ((records_in_page > 0)) || {
      error "aggregate records ended before the reported page count"
      return 1
    }
    ((offset + records_in_page <= 10#$JOB_RECORD_COUNT)) || {
      error "aggregate records exceeded the completed job page count"
      return 1
    }
    append_record_page "$records_in_page" || return 1
    offset=$((offset + records_in_page))
  done
}

finalize_output() {
  local encoded row cluster_json count
  if ! jq -s -e 'map(.cluster_id) as $ids | ($ids | length) == ($ids | unique | length)' \
    "$AGGREGATE_RECORDS_FILE" >/dev/null 2>&1; then
    error "Sumo returned duplicate cluster aggregate rows"
    return 1
  fi
  if ! jq -sr 'sort_by(.cluster_id)[] | @json | @base64' "$AGGREGATE_RECORDS_FILE" > "$SORTED_RECORDS_FILE" 2>/dev/null; then
    error "could not sort aggregate records"
    return 1
  fi
  while IFS= read -r encoded; do
    row=$(jq -Rr '@base64d' <<< "$encoded" 2>/dev/null) || {
      error "could not decode a sorted aggregate record"
      return 1
    }
    cluster_json=$(jq -c '.cluster_id' <<< "$row" 2>/dev/null) || {
      error "could not encode a cluster identifier"
      return 1
    }
    count=$(jq -er '.count | strings' <<< "$row" 2>/dev/null) || {
      error "could not read a validated aggregate count"
      return 1
    }
    printf '{"cluster_id":%s,"window_start":%s,"window_end":%s,"count":%s}\n' \
      "$cluster_json" "$START_JSON" "$END_JSON" "$count" >> "$OUTPUT_FILE" 2>/dev/null || {
      error "could not write normalized aggregate output"
      return 1
    }
  done < "$SORTED_RECORDS_FILE"
}

perform_fetch() {
  if ! create_job; then
    return 1
  fi
  if ! poll_job_until_complete; then
    return 1
  fi
  if ! fetch_records; then
    return 1
  fi
  if ! finalize_output; then
    return 1
  fi
  return 0
}

# Emit output only after both extraction and search deletion succeed.
fetch_with_cleanup() {
  local fetch_status cleanup_status
  # Shared deadline is read by the HTTP and search helpers.
  # shellcheck disable=SC2034
  SEARCH_DEADLINE_MS=$(( $(sumo_now_millis) + SUMO_SEARCH_TIMEOUT_SECONDS * 1000 ))
  set +e
  perform_fetch
  fetch_status=$?
  cleanup_status=0
  if [[ -n "$JOB_ID" || -n "${JOB_ID_CLEANUP_SEGMENT:-}" ]]; then
    delete_job
    cleanup_status=$?
  fi
  set -e

  ((fetch_status == 0)) || return "$fetch_status"
  ((cleanup_status == 0)) || {
    error "search job cleanup failed; normalized output was withheld"
    return "$cleanup_status"
  }
  cat "$OUTPUT_FILE"
}
