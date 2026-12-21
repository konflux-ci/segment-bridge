package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/redhat-appstudio/segment-bridge.git/testfixture"
	"github.com/stretchr/testify/require"
)

func TestSumoJob(t *testing.T) {
	// Same normalized aggregate used by the existing Sumo fetcher tests.
	const record = `{"cluster_id":"11111111-1111-4111-8111-111111111111","window_start":"2026-11-25T10:00:00Z","window_end":"2026-11-25T14:00:00Z","count":7}`
	const clusterID = "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		name, fetch, key, uploadStatus string
		wantClusters                   []string
		wantFailure                    bool
		mountedNetrc                   bool
	}{
		{"upload", "printf '%s\\n' '" + record + "'", "test-key", "0", []string{"11111111-1111-4111-8111-111111111111"}, false, false},
		{"empty", "exit 0", "test-key", "0", nil, false, false},
		{"fetch failure", "exit 1", "test-key", "0", nil, true, false},
		{"upload failure", "printf '%s\\n' '" + record + "'", "test-key", "22", []string{"11111111-1111-4111-8111-111111111111"}, true, false},
		{"no write key", "printf '%s\\n' '" + record + "'", "", "0", nil, true, false},
		{"mounted netrc", "printf '%s\\n' '" + record + "'", "", "0", []string{"11111111-1111-4111-8111-111111111111"}, false, true},
		{"write key overrides mounted netrc", "printf '%s\\n' '" + record + "'", "test-key", "0", []string{"11111111-1111-4111-8111-111111111111"}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			authDir := t.TempDir()
			scriptsDir, err := filepath.Abs("../scripts")
			require.NoError(t, err)
			// Neither startup helpers nor downstream commands may inherit credentials.
			const noCredentials = `
if [[ -v SUMO_ACCESS_ID || -v SUMO_ACCESS_KEY || -v SEGMENT_WRITE_KEY ]]; then
  echo "raw credentials inherited" >&2
  exit 93
fi
`
			for _, helper := range []string{"dirname", "readlink", "mktemp", "stat", "chmod"} {
				testfixture.WriteStub(t, dir, helper, "#!/bin/bash\n"+noCredentials+"exec /usr/bin/"+helper+" \"$@\"\n")
			}
			testfixture.WriteStub(t, dir, "fetch-sumo-cli-login-counts.sh", "#!/bin/bash\nset -eu\n"+noCredentials+`
[[ "$CLUSTER_ID" == 11111111-1111-4111-8111-111111111111 ]]
[[ "$SUMO_AUDIT_INDEX" == rh_rhtap_stage_audit ]]
[[ -r "$SUMO_AUTH_CONFIG_FILE" ]]
[[ $(stat -c %a "$SUMO_AUTH_CONFIG_FILE") == 600 ]]
[[ $(cat "$SUMO_AUTH_CONFIG_FILE") == 'user = "TEST_SUMO_ID:TEST_SUMO_KEY"' ]]
`+tc.fetch+"\n")
			// GNU split --filter launches an extra shell, which kcov cannot
			// instrument reliably when the test inherits exported SHELLOPTS.
			// Chunking itself is covered by the segment-mass-uploader tests.
			testfixture.WriteStub(t, dir, "split", `#!/bin/bash
set -o errexit -o nounset
[[ "$1" == --line-bytes ]]
[[ "$3" == --filter=segment-uploader.sh ]]
exec segment-uploader.sh
`)
			// The Sumo job must not query the local cluster or run Tekton sources.
			for _, helper := range []string{"get-konflux-public-info.sh", "kubectl", "oc"} {
				testfixture.WriteStub(t, dir, helper, "#!/bin/bash\n: > \"$TEST_SUMO_CLUSTER_ACCESS\"\nexit 79\n")
			}
			testfixture.WriteStub(t, dir, "curl", "#!/bin/bash\n"+noCredentials+`
while (($# > 0)); do
  if [[ "$1" == --netrc-file ]]; then
    cmp -s "$2" "$TEST_SUMO_EXPECTED_NETRC" || exit 94
    break
  fi
  shift
done
(($# > 0)) || exit 95
cat > "$TEST_SUMO_BATCH"
exit "$TEST_SUMO_UPLOAD_STATUS"
`)
			mountedNetrc := filepath.Join(dir, "mounted.netrc")
			const mountedAuth = "machine example.invalid login mounted-key password \"\"\n"
			if tc.mountedNetrc {
				require.NoError(t, os.WriteFile(mountedNetrc, []byte(mountedAuth), 0o600))
			}
			expectedAuth := mountedAuth
			if tc.key != "" {
				expectedAuth = "machine example.invalid login " + tc.key + " password \"\"\n"
			}
			expectedNetrc := filepath.Join(dir, "expected.netrc")
			require.NoError(t, os.WriteFile(expectedNetrc, []byte(expectedAuth), 0o600))
			batchFile := filepath.Join(dir, "batch.json")
			clusterAccessFile := filepath.Join(dir, "cluster-access")
			env := environWithoutTelemetryToggles(
				[]string{"PATH", "SEGMENT_WRITE_KEY", "SEGMENT_BATCH_API", "SEGMENT_BATCH_DATA_SIZE", "SHELLOPTS", "SUMO_ACCESS_ID", "SUMO_ACCESS_KEY", "SUMO_AUTH_CONFIG_FILE", "TMPDIR", "CLUSTER_ID", "SUMO_AUDIT_INDEX", "CURL_NETRC"},
				"PATH="+dir+":"+scriptsDir+":"+os.Getenv("PATH"),
				"SEGMENT_WRITE_KEY="+tc.key,
				"SEGMENT_BATCH_API=https://example.invalid/v1/batch",
				"SHELLOPTS=allexport:xtrace",
				"SUMO_ACCESS_ID=TEST_SUMO_ID", "SUMO_ACCESS_KEY=TEST_SUMO_KEY",
				"TMPDIR="+authDir,
				"TEST_SUMO_BATCH="+batchFile,
				"TEST_SUMO_CLUSTER_ACCESS="+clusterAccessFile,
				"TEST_SUMO_UPLOAD_STATUS="+tc.uploadStatus,
				"TEST_SUMO_EXPECTED_NETRC="+expectedNetrc,
				"CLUSTER_ID="+clusterID,
				"SUMO_AUDIT_INDEX=rh_rhtap_stage_audit",
				"FETCH_PIPELINERUNS=false", "FETCH_OPERATOR=false", "FETCH_NAMESPACES=false",
				"FETCH_COMPONENTS=false", "FETCH_APPLICATIONS=false", "FETCH_RELEASES=false",
			)
			if tc.mountedNetrc {
				env = append(env, "CURL_NETRC="+mountedNetrc)
			}
			stdout, stderr, exitCode := runMainJobWithEnv(t, linkSumoMainJob(t, dir), env)
			require.Equal(t, tc.wantFailure, exitCode != 0, "stderr: %s", stderr)
			require.NoFileExists(t, clusterAccessFile, "Sumo collection must not read the hosting cluster")
			require.NotContains(t, stdout+stderr, clusterID)
			require.NotContains(t, stdout+stderr, "test-key")
			require.NotContains(t, stdout+stderr, "TEST_SUMO_ID")
			require.NotContains(t, stdout+stderr, "TEST_SUMO_KEY")
			files, err := os.ReadDir(authDir)
			require.NoError(t, err)
			require.Empty(t, files, "both Sumo and Segment auth files must be cleaned up")
			if tc.mountedNetrc {
				contents, err := os.ReadFile(mountedNetrc)
				require.NoError(t, err, "caller-owned netrc must not be removed")
				require.Equal(t, mountedAuth, string(contents))
			}
			if len(tc.wantClusters) == 0 {
				require.NoFileExists(t, batchFile)
				return
			}
			body, err := os.ReadFile(batchFile)
			require.NoError(t, err)
			events := testfixture.CollectSegmentEventsFromBodies(t, []string{string(body)})
			require.Len(t, events, len(tc.wantClusters))
			for i, clusterID := range tc.wantClusters {
				event := events[i]
				testfixture.AssertSegmentTrackEnvelope(t, &event, clusterID)
				require.Equal(t, "CLI Token Issuances", event.Event)
				require.Equal(t, "2026-11-25T14:00:00Z", event.Timestamp)
				require.Equal(t, float64(7), event.Properties["count"])
				require.Equal(t, "2026-11-25T10:00:00Z", event.Properties["windowStart"])
				require.Equal(t, "2026-11-25T14:00:00Z", event.Properties["windowEnd"])
				require.Equal(t, testfixture.ComputeClusterIDHash(clusterID), event.Properties["clusterIdHash"])
				require.Contains(t, event.MessageID, "sumo-cli-token-issuances-"+testfixture.ComputeClusterIDHash(clusterID)+"-")
				require.Contains(t, event.MessageID, "2026-11-25T10:00:00Z-2026-11-25T14:00:00Z")
				require.NotContains(t, string(body), clusterID)
			}
			require.NotContains(t, string(body), testfixture.ComputeClusterIDHash("unrelated-host-cluster"))
		})
	}
}

func TestSumoJobResolvesClusterIdentity(t *testing.T) {
	const clusterID = "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		name, suppliedID, info, openShiftID string
		wantFailure                         bool
	}{
		{name: "public info", info: `{"data":{"info.json":"{\"clusterId\":\"` + clusterID + `\"}"}}`},
		{name: "OpenShift without operator", openShiftID: clusterID},
		{name: "OpenShift identity overrides different public info", openShiftID: clusterID,
			info: `{"data":{"info.json":"{\"clusterId\":\"22222222-2222-4222-8222-222222222222\"}"}}`},
		{name: "explicit identity", suppliedID: clusterID},
		{name: "explicit identity overrides discovered identities", suppliedID: clusterID,
			openShiftID: "22222222-2222-4222-8222-222222222222",
			info:        `{"data":{"info.json":"{\"clusterId\":\"33333333-3333-4333-8333-333333333333\"}"}}`},
		{name: "missing identity", wantFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			authDir := t.TempDir()
			batchFile := filepath.Join(dir, "batch.json")
			fetchFile := filepath.Join(dir, "fetch-called")
			clusterFile := filepath.Join(dir, "cluster-called")
			scriptsDir, err := filepath.Abs("../scripts")
			require.NoError(t, err)
			testfixture.WriteKubectlOcStubs(t, dir, `#!/bin/bash
set -euo pipefail
if [[ -v SEGMENT_WRITE_KEY || -v SUMO_ACCESS_ID || -v SUMO_ACCESS_KEY ]]; then
  echo "raw credentials inherited by cluster discovery" >&2
  exit 93
fi
: > "$TEST_SUMO_CLUSTER_CALLED"
case "$*" in
  *"configmap konflux-public-info"*)
    [[ -n "$TEST_SUMO_PUBLIC_INFO" ]] || exit 1
    printf '%s' "$TEST_SUMO_PUBLIC_INFO" ;;
  *"clusterversion version"*)
    [[ -n "$TEST_SUMO_OPENSHIFT_ID" ]] || exit 1
    printf '%s' "$TEST_SUMO_OPENSHIFT_ID" ;;
  *) exit 1 ;;
esac
`)
			testfixture.WriteStub(t, dir, "fetch-sumo-cli-login-counts.sh", `#!/bin/bash
set -euo pipefail
[[ "$CLUSTER_ID" == 11111111-1111-4111-8111-111111111111 ]]
[[ "$SUMO_AUDIT_INDEX" == example_audit_index ]]
[[ -r "$SUMO_AUTH_CONFIG_FILE" ]]
: > "$TEST_SUMO_FETCH_CALLED"
printf '%s\n' '{"cluster_id":"11111111-1111-4111-8111-111111111111","window_start":"2026-11-25T10:00:00Z","window_end":"2026-11-25T14:00:00Z","count":7}'
`)
			testfixture.WriteStub(t, dir, "split", "#!/bin/bash\nexec segment-uploader.sh\n")
			testfixture.WriteStub(t, dir, "curl", "#!/bin/bash\ncat > \"$TEST_SUMO_BATCH\"\n")
			env := environWithoutTelemetryToggles(
				[]string{"PATH", "CLUSTER_ID", "SEGMENT_WRITE_KEY", "SUMO_ACCESS_ID", "SUMO_ACCESS_KEY", "CURL_NETRC", "KUBECTL"},
				"PATH="+dir+":"+scriptsDir+":"+os.Getenv("PATH"), "CLUSTER_ID="+tc.suppliedID,
				"SEGMENT_WRITE_KEY=discovery-test-key", "SUMO_ACCESS_ID=discovery-sumo-id", "SUMO_ACCESS_KEY=discovery-sumo-key",
				"SUMO_AUDIT_INDEX=example_audit_index", "SEGMENT_BATCH_API=https://example.invalid/v1/batch",
				"TMPDIR="+authDir, "TEST_SUMO_BATCH="+batchFile, "TEST_SUMO_FETCH_CALLED="+fetchFile,
				"TEST_SUMO_CLUSTER_CALLED="+clusterFile, "TEST_SUMO_PUBLIC_INFO="+tc.info, "TEST_SUMO_OPENSHIFT_ID="+tc.openShiftID,
			)
			stdout, stderr, exitCode := runMainJobWithEnv(t, linkSumoMainJob(t, dir), env)
			require.Equal(t, tc.wantFailure, exitCode != 0, "stderr: %s", stderr)
			require.NotContains(t, stdout+stderr, "discovery-test-key")
			require.NotContains(t, stdout+stderr, "discovery-sumo-id")
			require.NotContains(t, stdout+stderr, "discovery-sumo-key")
			files, err := os.ReadDir(authDir)
			require.NoError(t, err)
			require.Empty(t, files)
			if tc.suppliedID != "" {
				require.NoFileExists(t, clusterFile, "an explicit identity should work without Kubernetes access")
			}
			if tc.wantFailure {
				require.NoFileExists(t, fetchFile)
				require.NoFileExists(t, batchFile)
				return
			}
			require.FileExists(t, fetchFile)
			body, err := os.ReadFile(batchFile)
			require.NoError(t, err)
			events := testfixture.CollectSegmentEventsFromBodies(t, []string{string(body)})
			require.Len(t, events, 1)
			require.Equal(t, testfixture.ComputeClusterIDHash(clusterID), events[0].Properties["clusterIdHash"])
			require.NotContains(t, string(body), clusterID)
		})
	}
}

func TestSumoToSegmentTransform(t *testing.T) {
	const record = `{"cluster_id":"cluster-123","window_start":"2026-11-25T10:00:00Z","window_end":"2026-11-25T14:00:00Z","count":7}`
	const clusterID = "tekton-resolved-cluster-id"
	script, err := filepath.Abs("../scripts/sumo-to-segment.sh")
	require.NoError(t, err)
	env := environWithoutTelemetryToggles([]string{"CLUSTER_ID"}, "CLUSTER_ID="+clusterID)
	stdout, stderr, exitCode := runScriptWithInputAndEnv(t, script, env, "\n"+record+"\n")
	require.Equal(t, 0, exitCode, "stderr: %s", stderr)

	var event testfixture.SegmentEvent
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(stdout)), &event))
	testfixture.AssertSegmentTrackEnvelope(t, &event, clusterID)
	require.Equal(t, testfixture.ComputeClusterIDHash(clusterID), event.Properties["clusterIdHash"])
	require.Contains(t, event.MessageID, "sumo-cli-token-issuances-"+testfixture.ComputeClusterIDHash(clusterID)+"-")
	require.NotContains(t, stdout, "cluster-123")
	require.NotContains(t, stdout, clusterID)
	require.Equal(t, "CLI Token Issuances", event.Event)
	require.Equal(t, "2026-11-25T14:00:00Z", event.Timestamp)
	require.Equal(t, float64(7), event.Properties["count"])
	require.Equal(t, "2026-11-25T10:00:00Z", event.Properties["windowStart"])
	require.Equal(t, "2026-11-25T14:00:00Z", event.Properties["windowEnd"])
}

func TestSegmentSinkDoesNotExportWriteKeyToSetupCommands(t *testing.T) {
	dir := t.TempDir()
	sink, err := filepath.Abs("../scripts/lib/segment-sink.sh")
	require.NoError(t, err)
	for _, helper := range []string{"mktemp", "sed", "chmod"} {
		testfixture.WriteStub(t, dir, helper, `#!/bin/bash
if [[ -v SEGMENT_WRITE_KEY || -v segment_write_key ]]; then
  echo "Segment write key inherited by `+helper+`" >&2
  exit 93
fi
exec /usr/bin/`+helper+` "$@"
`)
	}
	testfixture.WriteStub(t, dir, "sink.sh", `#!/bin/bash
set -euo pipefail
source "$TEST_SEGMENT_SINK_LIB"
segment_sink_init
`)

	const syntheticKey = "TEST_SEGMENT_SINK_KEY_DO_NOT_LEAK"
	env := environWithoutTelemetryToggles(
		[]string{"PATH", "SEGMENT_WRITE_KEY", "segment_write_key", "SEGMENT_BATCH_API", "TEST_SEGMENT_SINK_LIB"},
		"PATH="+dir+":"+os.Getenv("PATH"),
		"SEGMENT_WRITE_KEY="+syntheticKey,
		"segment_write_key=inherited-lowercase-key",
		"SEGMENT_BATCH_API=https://example.invalid/v1/batch",
		"TEST_SEGMENT_SINK_LIB="+sink,
	)
	stdout, stderr, exitCode := runMainJobWithEnv(t, filepath.Join(dir, "sink.sh"), env)

	require.Equal(t, 0, exitCode, "segment sink setup should succeed; stderr:\n%s", stderr)
	require.NotContains(t, stdout+stderr, syntheticKey)
}

func TestSegmentSinkRejectsInvalidMountedNetrc(t *testing.T) {
	dir := t.TempDir()
	sink, err := filepath.Abs("../scripts/lib/segment-sink.sh")
	require.NoError(t, err)
	empty := filepath.Join(dir, "empty.netrc")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	testfixture.WriteStub(t, dir, "sink.sh", `#!/bin/bash
set -euo pipefail
source "$TEST_SEGMENT_SINK_LIB"
segment_sink_init
`)
	for _, path := range []string{filepath.Join(dir, "missing.netrc"), empty, dir} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			env := environWithoutTelemetryToggles(
				[]string{"SEGMENT_WRITE_KEY", "CURL_NETRC"},
				"CURL_NETRC="+path, "TEST_SEGMENT_SINK_LIB="+sink,
			)
			stdout, stderr, exitCode := runMainJobWithEnv(t, filepath.Join(dir, "sink.sh"), env)
			require.NotZero(t, exitCode)
			require.Empty(t, stdout)
			require.Contains(t, stderr, "CURL_NETRC")
		})
	}
}

func TestTektonMainJobRejectsSumoArgument(t *testing.T) {
	script := linkMainJob(t, t.TempDir())
	env := environWithoutTelemetryToggles(nil)
	stdout, stderr, exitCode := runMainJobWithEnv(t, script, env, "sumo")
	require.Equal(t, 2, exitCode)
	require.Empty(t, stdout)
	require.Contains(t, stderr, "Sumo collection has a separate entrypoint: sumo-main-job.sh")
}
