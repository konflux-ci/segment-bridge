#!/usr/bin/env bash
# Sourceable aggregate pagination and NDJSON serialization. Source sumo-http.sh
# and sumo-search.sh first. The caller owns CLUSTER_ID, limits, and private files.

valid_record_page() {
  # jq expands $cluster_id from --arg, not the shell.
  # shellcheck disable=SC2016
  response_jq -e --arg cluster_id "$CLUSTER_ID" '
      ((.warning == null) or (.warning | type == "string")) and
      (.records | type == "array") and
      all(.records[].map;
        type == "object" and keys == ["cli_token_issuances", "cluster_id"] and
        (.cluster_id | type == "string" and length > 0) and
        .cluster_id == $cluster_id and
        (.cli_token_issuances | type == "string" and test("\\A(0|[1-9][0-9]*)\\z")))
    ' >/dev/null
}

append_record_page() {
  local expected_count="$1" extracted_records
  extracted_records=$(response_jq -c '.records | map({cluster_id:.map.cluster_id, count:.map.cli_token_issuances})') || {
    error "could not extract aggregate records page"
    return 1
  }
  if ! jq -e --argjson expected "$expected_count" \
    'type == "array" and length == $expected' <<< "$extracted_records" >/dev/null 2>&1; then
    error "aggregate record extraction did not match the validated page count"
    return 1
  fi
  jq -c '.[]' <<< "$extracted_records" >> "$AGGREGATE_RECORDS_FILE" 2>/dev/null || {
    error "could not serialize aggregate records page"
    return 1
  }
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
      error "aggregate records page had an invalid response, unexpected cluster ID, or malformed count"
      return 1
    fi
    page_warning=$(response_jq -r '((.warning != null) and (.warning != ""))') || {
      error "could not read aggregate records page warning"
      return 1
    }
    if [[ "$page_warning" == true ]]; then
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
  local duplicate_clusters
  if ! duplicate_clusters=$(jq -sr \
    'map(.cluster_id) as $ids | ($ids | length) != ($ids | unique | length)' \
    "$AGGREGATE_RECORDS_FILE" 2>/dev/null); then
    error "could not validate aggregate records"
    return 1
  fi
  if [[ "$duplicate_clusters" == true ]]; then
    error "Sumo returned duplicate cluster aggregate rows"
    return 1
  fi
  # Counts stay decimal strings until interpolation into final JSON text;
  # converting through jq numbers would round integers above 2^53.
  jq -sr --arg window_start "$START" --arg window_end "$END" '
    sort_by(.cluster_id)[] |
    "{\"cluster_id\":\(.cluster_id | tojson),\"window_start\":\($window_start | tojson),\"window_end\":\($window_end | tojson),\"count\":\(.count)}"
  ' "$AGGREGATE_RECORDS_FILE" > "$OUTPUT_FILE" 2>/dev/null || {
    error "could not sort or serialize normalized aggregate output"
    return 1
  }
}

perform_fetch() {
  create_job && poll_job_until_complete && fetch_records && finalize_output
}

# Emit output only after both extraction and search deletion succeed.
fetch_with_cleanup() {
  local fetch_status=0 cleanup_status=0
  # Shared deadline is read by the HTTP and search helpers.
  # shellcheck disable=SC2034
  SEARCH_DEADLINE_MS=$(( $(sumo_now_millis) + SUMO_SEARCH_TIMEOUT_SECONDS * 1000 ))
  perform_fetch || fetch_status=$?
  delete_job || cleanup_status=$?
  ((fetch_status == 0)) || return "$fetch_status"
  ((cleanup_status == 0)) || {
    error "search job cleanup failed; normalized output was withheld"
    return "$cleanup_status"
  }
  cat "$OUTPUT_FILE"
}
