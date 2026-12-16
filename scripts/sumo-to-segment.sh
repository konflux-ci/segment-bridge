#!/bin/bash
# Map normalized Sumo counts to anonymous Segment events (NDJSON).
# Usage: fetch-sumo-cli-login-counts.sh | sumo-to-segment.sh | segment-mass-uploader.sh
set +o xtrace +o verbose
set -o pipefail -o errexit -o nounset
: "${CLUSTER_ID:?CLUSTER_ID is required}"

SELFDIR="$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")"
while IFS= read -r record || [[ -n "$record" ]]; do
  [[ -z "$record" ]] && continue
  # Hash the same raw CLUSTER_ID that scopes the Sumo query and Tekton events.
  cluster_id_hash=$(printf '%s' "$CLUSTER_ID" | sha256sum | cut -c1-12)
  jq -c --arg cluster_id_hash "$cluster_id_hash" \
    -f "$SELFDIR/jq/transform-sumo.jq" <<< "$record"
done
