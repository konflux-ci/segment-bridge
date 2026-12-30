#!/bin/bash
# Shared cluster metadata discovery for the Tekton and Sumo entrypoints.
# Source this file, then call load_konflux_public_info. Explicit CLUSTER_ID wins.
# Pass --prefer-clusterversion only when the OpenShift audit UUID is required;
# that mode prefers ClusterVersion over public-info and never uses a namespace UID.

load_konflux_public_info() {
  # Prefer kubectl over oc when both exist (see fetch-konflux-op-records.sh). Override with KUBECTL=name.
  if [[ -n "${KUBECTL:-}" ]]; then
    if ! command -v "$KUBECTL" &>/dev/null; then
      echo "get-konflux-public-info.sh: KUBECTL=$KUBECTL not found in PATH" >&2
      return 1
    fi
  elif command -v kubectl &>/dev/null; then
    KUBECTL=kubectl
  elif command -v oc &>/dev/null; then
    KUBECTL=oc
  else
    echo "get-konflux-public-info.sh: need oc or kubectl in PATH" >&2
    return 1
  fi

  # RBAC: get on configmap/konflux-public-info in namespace konflux-info.
  # Read the configmap first — it may contain clusterId (operator-provided) as well as version info.
  INFO_JSON=""
  set +e
  INFO_JSON="$("$KUBECTL" get configmap konflux-public-info -n konflux-info -o json 2>/dev/null | jq -r '.data["info.json"]' 2>/dev/null)"
  _ret=$?
  set -e
  if [[ $_ret -ne 0 ]]; then
    INFO_JSON=""
  fi

  # Sumo needs OpenShift's audit identity even if public-info publishes a
  # different UUID. Prefer ClusterVersion before considering the configmap.
  # Keep this opt-in so Tekton retains its kube-system fallback and existing
  # event hashes. Sumo must not substitute a namespace UID for the audit UUID.
  if [[ "${1:-}" == "--prefer-clusterversion" && -z "${CLUSTER_ID:-}" ]]; then
    set +e
    CLUSTER_ID="$("$KUBECTL" get clusterversion version -o jsonpath='{.spec.clusterID}' 2>/dev/null)"
    _ret=$?
    set -e
    if [[ $_ret -ne 0 ]]; then
      CLUSTER_ID=""
    elif [[ -n "${CLUSTER_ID:-}" ]]; then
      export CLUSTER_ID
    fi
  fi

  # Tekton prefers the configmap; Sumo uses it only if ClusterVersion is unavailable.
  if [[ -z "${CLUSTER_ID:-}" && -n "${INFO_JSON:-}" ]]; then
    set +e
    _cm_cluster_id="$(printf '%s' "$INFO_JSON" | jq -r '.clusterId // empty' 2>/dev/null)"
    set -e
    if [[ -n "${_cm_cluster_id:-}" ]]; then
      CLUSTER_ID="$_cm_cluster_id"
      export CLUSTER_ID
    fi
  fi

  # Default fallback: CLUSTER_ID from kube-system namespace UID.
  if [[ "${1:-}" != "--prefer-clusterversion" && -z "${CLUSTER_ID:-}" ]]; then
    set +e
    CLUSTER_ID="$("$KUBECTL" get namespace kube-system -o jsonpath='{.metadata.uid}' 2>/dev/null)"
    _ret=$?
    set -e
    if [[ $_ret -ne 0 || -z "${CLUSTER_ID:-}" ]]; then
      echo "get-konflux-public-info.sh: could not read kube-system UID (CLUSTER_ID unset)" >&2
    else
      export CLUSTER_ID
    fi
  fi

  # Optional: KONFLUX_VERSION and KUBERNETES_VERSION from the configmap.
  if [[ -n "${INFO_JSON:-}" ]]; then
    set +e
    KONFLUX_VERSION="$(printf '%s' "$INFO_JSON" | jq -r '.konfluxVersion' 2>/dev/null)"
    _jq_ret=$?
    if ! KUBERNETES_VERSION="$(printf '%s' "$INFO_JSON" | jq -r '.kubernetesVersion' 2>/dev/null)"; then
      _jq_ret=1
    fi
    set -e
    if [[ $_jq_ret -eq 0 ]]; then
      export KONFLUX_VERSION KUBERNETES_VERSION
    else
      echo "get-konflux-public-info.sh: could not read konflux-public-info (KONFLUX_VERSION/KUBERNETES_VERSION unset)" >&2
    fi
  else
    echo "get-konflux-public-info.sh: could not read konflux-public-info (KONFLUX_VERSION/KUBERNETES_VERSION unset)" >&2
  fi
  return 0
}
