#!/bin/bash
# get-konflux-public-info.sh
#   Wrapper that sets CLUSTER_ID, KONFLUX_VERSION, KUBERNETES_VERSION from cluster
#   resources and runs the given command with those env vars.
#   Requires oc or kubectl and jq on PATH, and KUBECONFIG (or default) set.
#   When both oc and kubectl exist, kubectl is preferred (kwok tests). Set KUBECTL to override.
#
#   CLUSTER_ID priority for this wrapper (first match wins, unless set externally):
#     1. clusterId field in konflux-public-info ConfigMap.
#     2. kube-system namespace UID. The shared helper's optional
#        --prefer-clusterversion mode is reserved for callers that need the
#        OpenShift audit UUID (Sumo).
#
set -o pipefail -o errexit -o nounset

if [[ $# -eq 0 ]]; then
	echo "usage: $0 <command> [args...]" >&2
	exit 1
fi

SELFDIR="$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")"
# shellcheck source=SCRIPTDIR/lib/konflux-public-info.sh
source "$SELFDIR/lib/konflux-public-info.sh"
load_konflux_public_info

exec "$@"
