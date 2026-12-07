#!/bin/bash
# fetch-component-records.sh
#   List AppStudio Components cluster-wide and output each as one compact JSON line
#   to STDOUT (NDJSON-style, one record per line). Only components created
#   within the last COMPONENT_RECENT_HOURS are emitted (default 4 hours). The script
#   reads only from the cluster via kubectl/oc; no stdin.
#
#   This script is part of the Tekton/Konflux to Segment pipeline:
#   { ...; fetch-namespace-records.sh; fetch-component-records.sh; } |
#   get-konflux-public-info.sh tekton-to-segment.sh | ...
#
#   Environment:
#     COMPONENT_RECENT_HOURS  Creation time window in hours (default: 4).
#     COMPONENT_NOW_ISO       Optional. RFC3339 timestamp used as "now" for
#                             computing the window. Used by tests for
#                             deterministic filtering. If unset, system time is used.
#
#   If the Component API is not registered (CRD absent), kubectl/oc get fails
#   with messages that vary by client version or wording. We treat several
#   patterns as "API missing" (see is_component_api_missing_error), exit 0 with
#   a WARNING on stderr, and print nothing to stdout so the pipeline is not
#   aborted. Errors that look like RBAC (forbidden/unauthorized) always fail.
#
set -o pipefail -o errexit -o nounset

# is_component_api_missing_error: true when stderr suggests the Component kind
# is unknown / not served, not auth failure. Matches are intentionally broad
# (resource type + components, FQ name + not-found-ish phrases, "no matches for
# kind" Component, etc.) while excluding forbidden/unauthorized.
is_component_api_missing_error() {
	local err="$1"
	if grep -qiE 'forbidden|unauthorized' <<< "$err"; then
		return 1
	fi
	# "doesn't have a resource type … components" and variants (quotes/locale)
	if grep -qiE 'doesn.t have a resource type|does not have a resource type|do not have a resource type' <<< "$err" &&
		grep -qiE 'components|components\.appstudio\.redhat\.com' <<< "$err"; then
		return 0
	fi
	# Fully-qualified resource name in "unknown / not found" style errors
	if grep -qiF 'components.appstudio.redhat.com' <<< "$err" &&
		grep -qiE 'not[[:space:]]+found|could[[:space:]]+not[[:space:]]+find|unknown|unrecognized|not[[:space:]]+served|no[[:space:]]+matches' <<< "$err"; then
		return 0
	fi
	# Discovery / OpenShift-style phrasing (kind name near "no matches")
	if grep -qiE 'no matches for kind.{1,96}component' <<< "$err"; then
		return 0
	fi
	return 1
}

KUBECTL=""
if command -v oc &>/dev/null; then
	KUBECTL=oc
elif command -v kubectl &>/dev/null; then
	KUBECTL=kubectl
else
	echo "ERROR: oc or kubectl required but not found in PATH" >&2
	exit 1
fi

COMPONENT_RECENT_HOURS="${COMPONENT_RECENT_HOURS:-4}"
if [[ -n "${COMPONENT_NOW_ISO:-}" ]]; then
	NOW="$COMPONENT_NOW_ISO"
else
	NOW=$(date -u +%Y-%m-%dT%H:%M:%SZ)
fi
CUTOFF=$(date -u -d "${NOW} - ${COMPONENT_RECENT_HOURS} hours" +%Y-%m-%dT%H:%M:%SZ)

# Read one API page at a time. The ordinary JSON printer assembles the full list
# before writing. Stage matching records so a failed page can't publish a partial list.
WORK_DIR=$(mktemp -d)
trap 'rm -rf "$WORK_DIR"' EXIT
PAGE_FILE="$WORK_DIR/page.json"
OUTPUT_FILE="$WORK_DIR/components.ndjson"
KUBE_ERR="$WORK_DIR/kubectl.err"
SEEN_TOKENS="$WORK_DIR/seen-tokens"
: > "$OUTPUT_FILE"
: > "$SEEN_TOKENS"
CONTINUE_TOKEN=""
PAGE_NUMBER=0

while true; do
	PAGE_NUMBER=$((PAGE_NUMBER + 1))
	URL='/apis/appstudio.redhat.com/v1alpha1/components?limit=100'
	if [[ -n "$CONTINUE_TOKEN" ]]; then
		ENCODED_TOKEN=$(jq -nr --arg token "$CONTINUE_TOKEN" '$token | @uri')
		URL+="&continue=${ENCODED_TOKEN}"
	fi

	if ! "$KUBECTL" --request-timeout=30s get --raw "$URL" > "$PAGE_FILE" 2> "$KUBE_ERR"; then
		err=$(cat "$KUBE_ERR")
		# Raw requests for an unregistered resource return a generic 404.
		# Once paging starts, any request failure leaves an incomplete snapshot.
		if [[ "$PAGE_NUMBER" -eq 1 ]] && { is_component_api_missing_error "$err" ||
			grep -qF 'Error from server (NotFound): the server could not find the requested resource' <<< "$err"; }; then
			echo "WARNING: AppStudio Component API not registered; skipping component fetch" >&2
			exit 0
		fi
		echo "ERROR: fetching Component page ${PAGE_NUMBER}: $err" >&2
		exit 1
	fi
	if [[ -s "$KUBE_ERR" ]]; then
		echo "WARNING: $(cat "$KUBE_ERR")" >&2
	fi

	# The ordinary oc/kubectl JSON printer hides managedFields by default.
	# Preserve its output and creation-time selection when using the raw API.
	if ! jq -e '(.items | type == "array") and ((.metadata.continue | type) as $t | $t == "string" or $t == "null")' "$PAGE_FILE" > /dev/null ||
		! jq -c --arg cutoff "$CUTOFF" '
			.items[] | del(.metadata.managedFields) |
			.metadata.creationTimestamp as $created |
			select($created != null and ($created | fromdateiso8601) >= ($cutoff | fromdateiso8601))
		' "$PAGE_FILE" >> "$OUTPUT_FILE"; then
		echo "ERROR: jq failed processing component list page ${PAGE_NUMBER}" >&2
		exit 1
	fi

	CONTINUE_TOKEN=$(jq -r '.metadata.continue // empty' "$PAGE_FILE")
	if [[ -z "$CONTINUE_TOKEN" ]]; then
		break
	fi
	if grep -Fxq -- "$CONTINUE_TOKEN" "$SEEN_TOKENS"; then
		echo "ERROR: repeated continue token on Component page ${PAGE_NUMBER}" >&2
		exit 1
	fi
	printf '%s\n' "$CONTINUE_TOKEN" >> "$SEEN_TOKENS"
done

cat "$OUTPUT_FILE"
echo "Fetched Components from ${PAGE_NUMBER} API page(s)" >&2
