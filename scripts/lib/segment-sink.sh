#!/bin/bash
# Shared Segment authentication and upload sink for the job entrypoints.

SEGMENT_SINK_TMPNETRC=""

segment_sink_cleanup() {
  if [[ -n "${SEGMENT_SINK_TMPNETRC:-}" ]]; then
    rm -f -- "$SEGMENT_SINK_TMPNETRC"
    SEGMENT_SINK_TMPNETRC=""
  fi
}

segment_sink_init() {
  set +a
  set +o xtrace +o verbose

  # Bash preserves the export attribute when local shadows an exported variable.
  unset segment_write_key
  local segment_write_key="${SEGMENT_WRITE_KEY:-}"
  local segment_host
  unset SEGMENT_WRITE_KEY
  SEGMENT_SINK_TMPNETRC=""
  trap 'segment_sink_cleanup' EXIT

  if [[ -n "$segment_write_key" ]]; then
    SEGMENT_SINK_TMPNETRC=$(mktemp)
    segment_host=$(echo "${SEGMENT_BATCH_API:-https://api.segment.io/v1/batch}" | sed -E 's|https?://([^/]+).*|\1|')
    printf 'machine %s login %s password ""\n' "$segment_host" "$segment_write_key" > "$SEGMENT_SINK_TMPNETRC"
    unset segment_write_key
    chmod 600 "$SEGMENT_SINK_TMPNETRC"
    CURL_NETRC="$SEGMENT_SINK_TMPNETRC"
  elif [[ -n "${CURL_NETRC:-}" ]]; then
    unset segment_write_key
    if [[ ! -f "$CURL_NETRC" || ! -r "$CURL_NETRC" || ! -s "$CURL_NETRC" ]]; then
      echo "CURL_NETRC must name a readable non-empty credential file" >&2
      return 1
    fi
  else
    unset segment_write_key
    echo "No SEGMENT_WRITE_KEY configured and no CURL_NETRC supplied; skipping upload to Segment" >&2
    # This function is invoked indirectly by the job entrypoint.
    # shellcheck disable=SC2317
    segment_sink() { cat > /dev/null; }
    return 0
  fi
  export CURL_NETRC
  # This function is invoked indirectly by the job entrypoint.
  # shellcheck disable=SC2317
  segment_sink() { segment-mass-uploader.sh; }
}
