#!/bin/bash
# sumo-main-job.sh
#   Fetch the local cluster's Sumo CLI login count, map to Segment, and upload.
#   Resolve the OpenShift audit UUID; deployment supplies Sumo configuration.

set -o pipefail -o errexit -o nounset
set +a
set +o xtrace +o verbose
export -n SEGMENT_WRITE_KEY SUMO_ACCESS_ID SUMO_ACCESS_KEY
: "${SUMO_AUDIT_INDEX:?SUMO_AUDIT_INDEX is required}"
if [[ -z "${SEGMENT_WRITE_KEY:-}" && -z "${CURL_NETRC:-}" ]]; then
  echo "SEGMENT_WRITE_KEY or CURL_NETRC is required for Sumo uploads" >&2
  exit 1
fi

# SELFDIR follows $0 so tests can symlink this script into a stub directory
# and have PATH resolve there. REALDIR follows the real file so sourced
# libraries next to the script still load when $0 is a symlink.
SELFDIR="$(dirname "$0")"
PATH="$SELFDIR:${PATH#"$SELFDIR":}"
REALDIR="$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")"

# shellcheck source=SCRIPTDIR/lib/segment-sink.sh
source "$REALDIR/lib/segment-sink.sh"
segment_sink_init

: "${SUMO_ACCESS_ID:?SUMO_ACCESS_ID is required}" "${SUMO_ACCESS_KEY:?SUMO_ACCESS_KEY is required}"
sumo_auth_dir=$(mktemp -d "${TMPDIR:-/tmp}/sumo-auth.XXXXXX")
trap 'rm -rf -- "$sumo_auth_dir"; segment_sink_cleanup' EXIT

# shellcheck source=SCRIPTDIR/lib/sumo-http.sh
source "$REALDIR/lib/sumo-http.sh"
AUTH_CONFIG_FILE="$sumo_auth_dir/curl-auth.conf"
configure_sumo_auth

# Resolve public metadata after raw credentials have been cleared, preferring
# the OpenShift audit UUID for Sumo records. Explicit CLUSTER_ID supports
# running outside the target cluster.
if [[ -z "${CLUSTER_ID:-}" ]]; then
  # shellcheck source=SCRIPTDIR/lib/konflux-public-info.sh
  source "$REALDIR/lib/konflux-public-info.sh"
  load_konflux_public_info --prefer-clusterversion
fi
: "${CLUSTER_ID:?CLUSTER_ID could not be resolved; provide it or grant cluster metadata access}"
export CLUSTER_ID

records_file="$sumo_auth_dir/records.ndjson"
events_file="$sumo_auth_dir/events.ndjson"

# Keep fetch and transform failures from sending an empty Segment batch. The
# temporary directory is private and removed by the EXIT trap above.
SUMO_AUTH_CONFIG_FILE="$AUTH_CONFIG_FILE" fetch-sumo-cli-login-counts.sh > "$records_file"
sumo-to-segment.sh < "$records_file" > "$events_file"

if [[ -s "$events_file" ]]; then
  segment_sink < "$events_file"
fi
