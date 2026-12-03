#!/usr/bin/env bash
# Fetch aggregate successful browser-based CLI OAuth token issuance counts from
# Sumo Logic. The exact audited predicate and in-Sumo auditID deduplication live
# in sumo-cli-login-counts.query. Only normalized aggregate NDJSON is written to
# stdout. This is a standalone utility, not part of tekton-main-job.sh.
#
# Flow: use the last four UTC hours, start a Sumo search, wait until it finishes,
# read the per-cluster counts, delete the search, then print NDJSON.
#
# Usage:
#   fetch-sumo-cli-login-counts.sh
#
# Environment:
#   SUMO_ACCESS_ID              Sumo access ID (required; injected from Vault via the operator)
#   SUMO_ACCESS_KEY             Sumo access key (required; injected from Vault via the operator)
#   SUMO_CA_CERT_PATH           Optional CA bundle for the Sumo HTTPS endpoint
#   SUMO_SEARCH_TIMEOUT_SECONDS Overall search timeout in seconds (default 3600, max 86400)
#   SUMO_RECORDS_PAGE_SIZE      Aggregate records per page (default 10000, max 10000)
#
# Disable tracing before expanding credentials or reading API responses, even
# when invoked with bash -x or inherited SHELLOPTS from a traced parent job.
set +o xtrace +o verbose
set -o pipefail -o errexit -o nounset
# Credential and aggregate files should be readable only by this user.
umask 077

# The query file sits next to this script, whatever path was used to start it.
SELFDIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly SELFDIR
# shellcheck source=SCRIPTDIR/lib/sumo-http.sh
source "$SELFDIR/lib/sumo-http.sh"
# shellcheck source=SCRIPTDIR/lib/sumo-search.sh
source "$SELFDIR/lib/sumo-search.sh"
# shellcheck source=SCRIPTDIR/lib/sumo-records.sh
source "$SELFDIR/lib/sumo-records.sh"
readonly QUERY_FILE="$SELFDIR/sumo-cli-login-counts.query"

# The public API endpoint is fixed configuration, separate from credentials.
readonly SUMO_API_BASE="https://api.sumologic.com/api"

SUMO_ACCESS_ID="${SUMO_ACCESS_ID:-}"
SUMO_ACCESS_KEY="${SUMO_ACCESS_KEY:-}"
SUMO_CA_CERT_PATH="${SUMO_CA_CERT_PATH:-}"
SUMO_SEARCH_TIMEOUT_SECONDS="${SUMO_SEARCH_TIMEOUT_SECONDS:-3600}"
SUMO_RECORDS_PAGE_SIZE="${SUMO_RECORDS_PAGE_SIZE:-10000}"

# Fixed limits. Every run covers the last four hours.
readonly POLL_INTERVAL_SECONDS=25
readonly REQUEST_CONNECT_TIMEOUT_SECONDS=10
readonly REQUEST_MAX_TIME_SECONDS=30
readonly MAX_REQUEST_ATTEMPTS=4
readonly MAX_RECORD_PAGES=100000
readonly WINDOW_SECONDS=14400

# Filled in as the fetch runs. A zero deadline allows setup to finish before
# fetch_with_cleanup installs the bounded monotonic search deadline.
JOB_ID=""
JOB_RECORD_COUNT="0"
WARNING_SEEN=false
HTTP_STATUS=""
RESPONSE_BODY=""
SEARCH_DEADLINE_MS=0

fail() {
  error "$*"
  exit 1
}

usage() {
  cat <<'USAGE'
Usage: fetch-sumo-cli-login-counts.sh

Fetch normalized per-cluster CLI OAuth token issuance counts for the trailing
four UTC hours, ending at startup. Set SUMO_ACCESS_ID and SUMO_ACCESS_KEY to
dedicated Sumo credentials; do not reuse Segment credentials.
USAGE
}

# True for a whole number from 1 through maximum. The length check avoids
# overflow, and 10# stops bash from reading a leading zero as octal.
valid_positive_integer() {
  local value="$1" maximum="$2"
  [[ "$value" =~ ^[1-9][0-9]*$ ]] || return 1
  ((${#value} <= ${#maximum})) || return 1
  ((10#$value <= 10#$maximum))
}

usage_error() {
  error "$1"
  usage >&2
  exit 2
}

# The time window is automatic; only help is accepted as an argument.
if (($# > 0)); then
  case "$1" in
    --help|-h)
      usage
      exit 0
      ;;
    *)
      usage_error "unknown argument: $1"
      ;;
  esac
fi

# Turn epoch seconds back into YYYY-MM-DDTHH:MM:SSZ.
format_utc_epoch() {
  local epoch="$1" formatted
  if formatted=$(date -u -d "@$epoch" +'%Y-%m-%dT%H:%M:%SZ' 2>/dev/null); then
    printf '%s' "$formatted"
  elif formatted=$(date -u -r "$epoch" +'%Y-%m-%dT%H:%M:%SZ' 2>/dev/null); then
    printf '%s' "$formatted"
  else
    return 1
  fi
}

# Capture now once so the same four-hour UTC window is used for every page.
if ! END_EPOCH=$(date -u +%s 2>/dev/null); then
  fail "could not determine the current UTC time"
fi
START_EPOCH=$((END_EPOCH - WINDOW_SECONDS))
START=$(format_utc_epoch "$START_EPOCH") || fail "could not format the UTC window start"
END=$(format_utc_epoch "$END_EPOCH") || fail "could not format the UTC window end"

# Check credentials, limits, and local tools before any network call.
valid_positive_integer "$SUMO_SEARCH_TIMEOUT_SECONDS" 86400 || fail "SUMO_SEARCH_TIMEOUT_SECONDS must be between 1 and 86400"
valid_positive_integer "$SUMO_RECORDS_PAGE_SIZE" 10000 || fail "SUMO_RECORDS_PAGE_SIZE must be between 1 and 10000"
[[ -n "$SUMO_ACCESS_ID" ]] || fail "SUMO_ACCESS_ID is required"
[[ -n "$SUMO_ACCESS_KEY" ]] || fail "SUMO_ACCESS_KEY is required"
[[ "$SUMO_ACCESS_ID" != *$'\n'* && "$SUMO_ACCESS_ID" != *$'\r'* ]] || fail "SUMO_ACCESS_ID must not contain line breaks"
[[ "$SUMO_ACCESS_KEY" != *$'\n'* && "$SUMO_ACCESS_KEY" != *$'\r'* ]] || fail "SUMO_ACCESS_KEY must not contain line breaks"

if [[ -n "$SUMO_CA_CERT_PATH" ]]; then
  [[ -f "$SUMO_CA_CERT_PATH" && -r "$SUMO_CA_CERT_PATH" && -s "$SUMO_CA_CERT_PATH" ]] || fail "SUMO_CA_CERT_PATH must name a readable non-empty CA file"
fi

for required_command in curl jq date mktemp; do
  command -v "$required_command" >/dev/null 2>&1 || fail "required command not found: $required_command"
done
[[ -r "$QUERY_FILE" && -s "$QUERY_FILE" ]] || fail "Sumo query asset is missing or empty"

# Only credentials, the fixed query request, and validated aggregates go here.
# Unvalidated API responses stay in memory, including error bodies and metadata.
# The trap removes the directory on any exit, including failure.
TMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/sumo-cli-login.XXXXXX") || fail "could not create a private temporary directory"
trap 'rm -rf -- "$TMP_DIR"' EXIT
readonly REQUEST_FILE="$TMP_DIR/request.json"
readonly AUTH_CONFIG_FILE="$TMP_DIR/curl-auth.conf"
readonly AGGREGATE_RECORDS_FILE="$TMP_DIR/records.ndjson"
readonly SORTED_RECORDS_FILE="$TMP_DIR/records.sorted"
readonly OUTPUT_FILE="$TMP_DIR/output.ndjson"
: > "$AGGREGATE_RECORDS_FILE"
: > "$OUTPUT_FILE"

# Escape \ and " so the access id and key are safe in curl's config file.
configure_sumo_auth

QUERY=$(cat "$QUERY_FILE") || fail "could not read the Sumo query asset"
START_JSON=$(jq -cn --arg value "$START" '$value') || fail "could not encode the start boundary"
END_JSON=$(jq -cn --arg value "$END" '$value') || fail "could not encode the end boundary"

fetch_with_cleanup
