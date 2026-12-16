#!/bin/bash
# tekton-to-segment.sh
#   Transform PipelineRun records from Tekton Results into anonymous Segment events.
#   NO PII is collected - only execution metrics.
#
#   For each PipelineRun, two events are emitted (retroactively):
#     1. "PipelineRun Started"   - timestamped at status.startTime
#     2. "PipelineRun Completed" - timestamped at status.completionTime
#
#   For each Namespace (Konflux tenant namespaces from fetch-namespace-records.sh),
#   one event is emitted:
#     "Namespace Created" - timestamped at metadata.creationTimestamp
#
#   For each Component (from fetch-component-records.sh or inline records), one event:
#     "Component Created" - timestamped at metadata.creationTimestamp
#
#   For each Application (from fetch-application-records.sh), one event:
#     "Application Created" - timestamped at metadata.creationTimestamp
#
#   For each Release (from fetch-release-records.sh), up to two events:
#     "Release Created"  - timestamped at metadata.creationTimestamp
#     "Release Released" - timestamped at status.completionTime (only when present)
#
#   This script is part of the Tekton Results bridge pipeline:
#   ... | tekton-to-segment.sh | segment-mass-uploader.sh
#
#   Privacy: Namespace names are hashed with SHA256(namespace:cluster_id) to prevent
#   identification while still allowing correlation within a cluster.
#   Component and application names use SHA256(name:namespace:cluster_id) (12 hex chars).
#
set -o pipefail -o errexit -o nounset

# SELFDIR follows $0 so tests can symlink this script and still find jq/.
# REALDIR follows the real file so sourced libs load when $0 is a symlink.
SELFDIR="$(cd "$(dirname "$0")" && pwd)"
REALDIR="$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")"
# shellcheck source=SCRIPTDIR/lib/toggle.sh
source "$REALDIR/lib/toggle.sh"

# ======= Parameters ======
# The following variables can be set from outside the script by setting
# similarly named environment variables.
#
# Cluster ID used for namespace hashing (anonymization).
# On OpenShift: Konflux public-info clusterId (currently ClusterVersion.spec.clusterID)
# On vanilla K8s: typically set to kube-system namespace UID
# The CronJob/Operator is responsible for setting this value.
CLUSTER_ID="${CLUSTER_ID:-anonymous}"
#
# Optional Konflux public info (e.g. from get-konflux-public-info.sh).
# When CLUSTER_ID is non-empty, clusterIdHash is added to properties and
# context.device.id is set to the same value. When KONFLUX_VERSION and/or
# KUBERNETES_VERSION are set, those are added to properties.
# get-konflux-public-info.sh may leave them unset when the configmap/namespace is
# missing or not accessible.
# KONFLUX_VERSION="${KONFLUX_VERSION:-}"
# KUBERNETES_VERSION="${KUBERNETES_VERSION:-}"
#
# Emit a Segment Bridge Heartbeat at the end of the transform. Only the
# literal value "false" (case-insensitive) disables it; any other value
# fails open. Default: enabled.
# EMIT_HEARTBEAT="${EMIT_HEARTBEAT:-true}"
#
# === End of parameters ===

_emit_heartbeat=$(resolve_toggle EMIT_HEARTBEAT)
# Intentional second log: this script also runs standalone, outside the main job.
echo "Effective telemetry toggles: EMIT_HEARTBEAT=${_emit_heartbeat}" >&2

# hash_namespace: Compute SHA256 hash of namespace:cluster_id (first 12 chars)
# This provides anonymization while preserving correlation within a cluster.
# Arguments:
#   $1 - namespace name
# Output:
#   12-character hex hash to stdout
hash_namespace() {
  local ns="$1"
  echo -n "${ns}:${CLUSTER_ID}" | sha256sum | cut -c1-12
}

# hash_cluster_id: Compute SHA256 hash of CLUSTER_ID (first 12 chars).
# Used to add an anonymized cluster identifier to Segment events when Konflux info is present.
hash_cluster_id() {
  echo -n "$CLUSTER_ID" | sha256sum | cut -c1-12
}

# hash_component_identity: SHA256(componentName:namespace:cluster_id), first 12 hex chars.
hash_component_identity() {
  local name="$1"
  local ns="$2"
  echo -n "${name}:${ns}:${CLUSTER_ID}" | sha256sum | cut -c1-12
}

# hash_application_in_namespace: SHA256(application:namespace:cluster_id), first 12 hex chars.
hash_application_in_namespace() {
  local application="$1"
  local ns="$2"
  echo -n "${application}:${ns}:${CLUSTER_ID}" | sha256sum | cut -c1-12
}

# hash_release_identity: SHA256(releaseName:namespace:cluster_id), first 12 hex chars.
hash_release_identity() {
  local name="$1"
  local ns="$2"
  echo -n "${name}:${ns}:${CLUSTER_ID}" | sha256sum | cut -c1-12
}

# hash_snapshot_in_namespace: SHA256(snapshot:namespace:cluster_id), first 12 hex chars.
hash_snapshot_in_namespace() {
  local snapshot="$1"
  local ns="$2"
  echo -n "${snapshot}:${ns}:${CLUSTER_ID}" | sha256sum | cut -c1-12
}

# hash_release_plan_in_namespace: SHA256(releasePlan:namespace:cluster_id), first 12 hex chars.
hash_release_plan_in_namespace() {
  local release_plan="$1"
  local ns="$2"
  echo -n "${release_plan}:${ns}:${CLUSTER_ID}" | sha256sum | cut -c1-12
}

# transform_konflux_record: Transform a single Konflux CR JSON into two Segment events
#   (Operator Deployment Started + Completed).
# Arguments:
#   $1 - Konflux CR JSON record
#   $2 - Pre-computed namespace hash
#   $3 - Pre-computed cluster ID hash (empty when Konflux info not added)
# Output:
#   Two Segment event JSON lines to stdout (one per event)
transform_konflux_record() {
  local record="$1"
  local ns_hash="$2"
  local cluster_id_hash="$3"

  echo "$record" | jq -c -f "$SELFDIR/jq/transform-konflux.jq" \
    --arg ns_hash "$ns_hash" \
    --arg cluster_id_hash "$cluster_id_hash" \
    --arg konflux_version "${KONFLUX_VERSION:-}" \
    --arg kubernetes_version "${KUBERNETES_VERSION:-}"
}

# transform_record: Transform a single PipelineRun JSON into two Segment events
#   (Started + Completed), both generated retroactively from completed data.
# Arguments:
#   $1 - PipelineRun JSON record
#   $2 - Pre-computed namespace hash
#   $3 - Pre-computed cluster ID hash (empty when Konflux info not added)
# Output:
#   Two Segment event JSON lines to stdout (one per event)
transform_record() {
  local record="$1"
  local ns_hash="$2"
  local cluster_id_hash="$3"

  echo "$record" | jq -c -f "$SELFDIR/jq/transform-record.jq" \
    --arg ns_hash "$ns_hash" \
    --arg cluster_id_hash "$cluster_id_hash" \
    --arg konflux_version "${KONFLUX_VERSION:-}" \
    --arg kubernetes_version "${KUBERNETES_VERSION:-}"
}

# transform_namespace_record: Transform a single Namespace JSON into one Segment event
#   (Namespace Created). Timestamp is metadata.creationTimestamp.
# Arguments:
#   $1 - Namespace JSON record
#   $2 - Pre-computed namespace hash (from metadata.name + CLUSTER_ID)
#   $3 - Pre-computed cluster ID hash (empty when Konflux info not added)
# Output:
#   One Segment event JSON line to stdout
transform_namespace_record() {
  local record="$1"
  local ns_hash="$2"
  local cluster_id_hash="$3"

  echo "$record" | jq -c -f "$SELFDIR/jq/transform-namespace.jq" \
    --arg ns_hash "$ns_hash" \
    --arg cluster_id_hash "$cluster_id_hash" \
    --arg konflux_version "${KONFLUX_VERSION:-}" \
    --arg kubernetes_version "${KUBERNETES_VERSION:-}"
}

# transform_component_record: Transform a single Component JSON into one Segment event
#   (Component Created). Timestamp is metadata.creationTimestamp.
# Arguments:
#   $1 - Component JSON record
#   $2 - Pre-computed namespace hash (metadata.namespace + CLUSTER_ID)
#   $3 - Pre-computed component hash (name:namespace:CLUSTER_ID)
#   $4 - Pre-computed application hash (spec.application:namespace:CLUSTER_ID)
#   $5 - Pre-computed cluster ID hash (empty when Konflux info not added)
transform_component_record() {
  local record="$1"
  local ns_hash="$2"
  local component_hash="$3"
  local application_hash="$4"
  local cluster_id_hash="$5"

  echo "$record" | jq -c -f "$SELFDIR/jq/transform-component.jq" \
    --arg ns_hash "$ns_hash" \
    --arg component_hash "$component_hash" \
    --arg application_hash "$application_hash" \
    --arg cluster_id_hash "$cluster_id_hash" \
    --arg konflux_version "${KONFLUX_VERSION:-}" \
    --arg kubernetes_version "${KUBERNETES_VERSION:-}"
}

# transform_release_record: Transform a single Release JSON into two Segment events
#   (Release Created + Release Released).
# Arguments:
#   $1 - Release JSON record
#   $2 - Pre-computed namespace hash (metadata.namespace + CLUSTER_ID)
#   $3 - Pre-computed release hash (name:namespace:CLUSTER_ID)
#   $4 - Pre-computed snapshot hash (spec.snapshot:namespace:CLUSTER_ID)
#   $5 - Pre-computed release plan hash (spec.releasePlan:namespace:CLUSTER_ID)
#   $6 - Pre-computed cluster ID hash (empty when Konflux info not added)
transform_release_record() {
  local record="$1"
  local ns_hash="$2"
  local release_hash="$3"
  local snapshot_hash="$4"
  local release_plan_hash="$5"
  local cluster_id_hash="$6"

  echo "$record" | jq -c -f "$SELFDIR/jq/transform-release.jq" \
    --arg ns_hash "$ns_hash" \
    --arg release_hash "$release_hash" \
    --arg snapshot_hash "$snapshot_hash" \
    --arg release_plan_hash "$release_plan_hash" \
    --arg cluster_id_hash "$cluster_id_hash" \
    --arg konflux_version "${KONFLUX_VERSION:-}" \
    --arg kubernetes_version "${KUBERNETES_VERSION:-}"
}

# transform_application_record: Transform a single Application JSON into one Segment event
#   (Application Created). Timestamp is metadata.creationTimestamp.
# Arguments:
#   $1 - Application JSON record
#   $2 - Pre-computed namespace hash (metadata.namespace + CLUSTER_ID)
#   $3 - Pre-computed application hash (name:namespace:CLUSTER_ID)
#   $4 - Pre-computed cluster ID hash (empty when Konflux info not added)
transform_application_record() {
  local record="$1"
  local ns_hash="$2"
  local application_hash="$3"
  local cluster_id_hash="$4"

  echo "$record" | jq -c -f "$SELFDIR/jq/transform-application.jq" \
    --arg ns_hash "$ns_hash" \
    --arg application_hash "$application_hash" \
    --arg cluster_id_hash "$cluster_id_hash" \
    --arg konflux_version "${KONFLUX_VERSION:-}" \
    --arg kubernetes_version "${KUBERNETES_VERSION:-}"
}

# Precompute cluster ID hash when Konflux info will be added (so we never send raw cluster ID)
cluster_id_hash=""
if [[ -n "${CLUSTER_ID:-}" ]]; then
  cluster_id_hash=$(hash_cluster_id)
fi

# Process each PipelineRun JSON record from stdin
# We use a while loop because jq doesn't have native SHA256, so we compute
# the namespace hash in bash for each record.
while IFS= read -r record; do
  # Skip empty lines
  [[ -z "$record" ]] && continue

  # Process only PipelineRun and Konflux resources
  kind=$(echo "$record" | jq -r '.kind // ""')
  if [[ "$kind" == "Konflux" ]]; then
    ns=$(echo "$record" | jq -r '.metadata.namespace // "unknown"')
    ns_hash=$(hash_namespace "$ns")
    transform_konflux_record "$record" "$ns_hash" "$cluster_id_hash"
    continue
  fi
  if [[ "$kind" == "Namespace" ]]; then
    # Hash by namespace name (same as PipelineRun namespace hashing)
    ns=$(echo "$record" | jq -r '.metadata.name // "unknown"')
    ns_hash=$(hash_namespace "$ns")
    transform_namespace_record "$record" "$ns_hash" "$cluster_id_hash"
    continue
  fi
  if [[ "$kind" == "Component" ]]; then
    ns=$(echo "$record" | jq -r '.metadata.namespace // "unknown"')
    comp_name=$(echo "$record" | jq -r '.metadata.name // "unknown"')
    application=$(echo "$record" | jq -r '.spec.application // ""')
    ns_hash=$(hash_namespace "$ns")
    component_hash=$(hash_component_identity "$comp_name" "$ns")
    application_hash=$(hash_application_in_namespace "$application" "$ns")
    transform_component_record "$record" "$ns_hash" "$component_hash" \
      "$application_hash" "$cluster_id_hash"
    continue
  fi
  if [[ "$kind" == "Application" ]]; then
    ns=$(echo "$record" | jq -r '.metadata.namespace // "unknown"')
    app_name=$(echo "$record" | jq -r '.metadata.name // "unknown"')
    ns_hash=$(hash_namespace "$ns")
    application_hash=$(hash_application_in_namespace "$app_name" "$ns")
    transform_application_record "$record" "$ns_hash" "$application_hash" \
      "$cluster_id_hash"
    continue
  fi
  if [[ "$kind" == "Release" ]]; then
    ns=$(echo "$record" | jq -r '.metadata.namespace // "unknown"')
    rel_name=$(echo "$record" | jq -r '.metadata.name // "unknown"')
    snapshot=$(echo "$record" | jq -r '.spec.snapshot // ""')
    release_plan=$(echo "$record" | jq -r '.spec.releasePlan // ""')
    ns_hash=$(hash_namespace "$ns")
    release_hash=$(hash_release_identity "$rel_name" "$ns")
    snapshot_hash=$(hash_snapshot_in_namespace "$snapshot" "$ns")
    release_plan_hash=$(hash_release_plan_in_namespace "$release_plan" "$ns")
    transform_release_record "$record" "$ns_hash" "$release_hash" \
      "$snapshot_hash" "$release_plan_hash" "$cluster_id_hash"
    continue
  fi
  [[ "$kind" != "PipelineRun" ]] && continue

  # Extract namespace and compute SHA256 hash
  ns=$(echo "$record" | jq -r '.metadata.namespace // "unknown"')
  ns_hash=$(hash_namespace "$ns")

  # Transform to Segment events (outputs two lines: Started + Completed)
  transform_record "$record" "$ns_hash" "$cluster_id_hash"
done

# Emit a heartbeat event so Segment can tell this cluster is alive and
# segment-bridge is running, even when no real records were processed.
if [[ "${_emit_heartbeat}" == true ]]; then
  heartbeat_ts="${HEARTBEAT_TIMESTAMP:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}"
  jq -n -c -f "$SELFDIR/jq/heartbeat.jq" \
    --arg cluster_id_hash "$cluster_id_hash" \
    --arg timestamp "$heartbeat_ts" \
    --arg konflux_version "${KONFLUX_VERSION:-}" \
    --arg kubernetes_version "${KUBERNETES_VERSION:-}"
fi
