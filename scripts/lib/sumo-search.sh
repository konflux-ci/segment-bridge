#!/usr/bin/env bash
# Sourceable search-job lifecycle. Source sumo-http.sh first. The caller owns
# the query, UTC window, state, deadline, and private request-file location.

create_job() {
  local create_warning
  JOB_ID=""
  JOB_ID_CLEANUP_SEGMENT=""
  if ! jq -nc \
    --arg query "$QUERY" \
    --arg from "$START" \
    --arg to "$END" \
    '{query:$query, from:$from, to:$to, timezone:"UTC", intervalTimeType:"messageTime", requiresRawMessages:"false"}' \
    > "$REQUEST_FILE" 2>/dev/null; then
    error "could not encode the search request"
    return 1
  fi

  if ! http_request POST "$SUMO_API_BASE/v2/search/jobs" "search job creation" "$REQUEST_FILE"; then
    return 1
  fi
  # Read any 2xx body so a bad payload is reported clearly, then accept
  # only 202, which means Sumo took the job.
  if ! [[ "$HTTP_STATUS" =~ ^2[0-9][0-9]$ ]]; then
    http_status_ok "search job creation" 202 || return 1
  fi

  if ! response_jq -e '(.id | type == "string") and (.id | length > 0)' >/dev/null; then
    error "search job creation returned an invalid response"
    return 1
  fi
  JOB_ID_CLEANUP_SEGMENT=$(response_jq -r '.id | @uri') || {
    error "could not encode the search job identifier for cleanup"
    return 1
  }
  if ! response_jq -e '.id | test("\\A[A-Za-z0-9._-]+\\z") and . != "." and . != ".."' >/dev/null; then
    error "search job creation returned an invalid identifier"
    return 1
  fi
  JOB_ID=$(response_jq -r '.id') || {
    error "could not read the search job identifier"
    return 1
  }
  if ! response_jq -e '(.warning == null) or (.warning | type == "string")' >/dev/null; then
    error "search job creation returned an invalid warning field"
    return 1
  fi
  create_warning=$(response_jq -r 'if .warning == null then false else (.warning != "") end') || {
    error "search job creation returned an invalid warning field"
    return 1
  }
  [[ "$create_warning" == true ]] && WARNING_SEEN=true

  http_status_ok "search job creation" 202 || return 1
  return 0
}

poll_job_until_complete() {
  local state warning_or_error record_count now_millis remaining_millis delay_millis
  [[ -n "$JOB_ID" && "$JOB_ID" =~ ^[A-Za-z0-9._-]+$ ]] || {
    error "search job creation returned an invalid identifier"
    return 1
  }
  while true; do
    if ! http_request GET "$SUMO_API_BASE/v2/search/jobs/$JOB_ID" "search job status"; then
      return 1
    fi
    http_status_ok "search job status" 200 || return 1
    if ! response_jq -e '
        (.state | type == "string") and
        ((.warning == null) or (.warning | type == "string")) and
        ((.pendingWarnings == null) or (.pendingWarnings | type == "array")) and
        all((.pendingWarnings // [])[]; type == "string") and
        ((.pendingErrors == null) or (.pendingErrors | type == "array")) and
        all((.pendingErrors // [])[]; type == "string")
      ' >/dev/null; then
      error "search job status returned an invalid response"
      return 1
    fi

    state=$(response_jq -r '.state') || {
      error "could not read search job state"
      return 1
    }
    warning_or_error=$(response_jq -r '
        ((.warning != null) and (.warning != "")) or
        ((.pendingWarnings // []) | length > 0) or
        ((.pendingErrors // []) | length > 0)
      ') || {
      error "could not read search job warnings and errors"
      return 1
    }
    [[ "$warning_or_error" == true ]] && WARNING_SEEN=true

    case "$state" in
      'DONE GATHERING RESULTS')
        [[ "$WARNING_SEEN" == false ]] || {
          error "search job reported warnings or errors; refusing potentially incomplete results"
          return 1
        }
        record_count=$(response_jq -er '
            if ((.recordCount | type) == "number") and
               (.recordCount >= 0) and
               (.recordCount == (.recordCount | floor))
            then (.recordCount | tostring)
            else empty end
          ') || {
          error "completed search job has an invalid aggregate record count"
          return 1
        }
        [[ "$record_count" =~ ^(0|[1-9][0-9]*)$ && ${#record_count} -le 9 ]] || {
          error "completed search job exceeds the supported aggregate page bound"
          return 1
        }
        # Public result consumed by the aggregate pagination caller.
        # shellcheck disable=SC2034
        JOB_RECORD_COUNT="$record_count"
        return 0
        ;;
      'NOT STARTED'|'GATHERING RESULTS'|'GATHERING RESULTS FROM SUBQUERIES')
        # Still running. Any other state means the search will not finish.
        ;;
      *)
        error "search job ended in an incomplete or unrecognized state"
        return 1
        ;;
    esac

    delay_millis=$((POLL_INTERVAL_SECONDS * 1000))
    if ((SEARCH_DEADLINE_MS > 0)); then
      now_millis=$(sumo_now_millis)
      if ((now_millis >= SEARCH_DEADLINE_MS)); then
        error "search job exceeded SUMO_SEARCH_TIMEOUT_SECONDS"
        return 1
      fi
      remaining_millis=$((SEARCH_DEADLINE_MS - now_millis))
      ((delay_millis <= remaining_millis)) || delay_millis="$remaining_millis"
    fi
    sleep "$(sumo_millis_to_seconds "$delay_millis")"
  done
}

delete_job() {
  local saved_deadline="$SEARCH_DEADLINE_MS" request_status cleanup_deadline_ms encoded_job_id="${JOB_ID_CLEANUP_SEGMENT:-}"
  [[ -n "$JOB_ID" || -n "$encoded_job_id" ]] || return 0
  if [[ -z "$encoded_job_id" ]]; then
    encoded_job_id=$(jq -nr --arg id "$JOB_ID" '$id | @uri') || {
      error "could not encode the search job identifier for cleanup"
      return 1
    }
  fi
  # Percent-encode dot-only IDs too, so they cannot become URL path traversal.
  if [[ "$encoded_job_id" == "." || "$encoded_job_id" == ".." ]]; then
    encoded_job_id=${encoded_job_id//./%2E}
  fi
  # Give cleanup a bounded window after the search deadline has expired.
  cleanup_deadline_ms=$(( $(sumo_now_millis) + 5000 ))
  SEARCH_DEADLINE_MS="$cleanup_deadline_ms"
  if http_request DELETE "$SUMO_API_BASE/v2/search/jobs/$encoded_job_id" "search job cleanup"; then
    request_status=0
  else
    request_status=$?
  fi
  SEARCH_DEADLINE_MS="$saved_deadline"
  if ((request_status != 0)); then
    return 1
  fi
  [[ "$HTTP_STATUS" == 404 ]] && return 0
  http_status_ok "search job cleanup" 200 || return 1
  return 0
}
