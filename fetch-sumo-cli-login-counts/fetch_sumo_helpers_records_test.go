package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/redhat-appstudio/segment-bridge.git/containerfixture"
)

const localClusterID = "11111111-1111-4111-8111-111111111111"

func newSumoTestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	require.NoError(t, server.Listener.Close())
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	server.Listener = listener
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

type sumoJobCalls struct {
	polls, records, deletes atomic.Int32
	created                 chan []byte
}

// newSumoJobServer supplies static lifecycle responses. Tests with pagination,
// changing states, or privacy inspection keep their specialized handlers.
func newSumoJobServer(t *testing.T, createBody, statusBody, recordsBody string, deleteStatus int) (*httptest.Server, *sumoJobCalls) {
	t.Helper()
	if createBody == "" {
		createBody = `{"id":"job"}`
	}
	if statusBody == "" {
		statusBody = `{"state":"DONE GATHERING RESULTS","recordCount":0}`
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(createBody), &created) // Invalid create bodies are intentional fixtures.
	calls := &sumoJobCalls{created: make(chan []byte, 1)}
	base := "/api/v2/search/jobs"
	job := base + "/" + created.ID
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == base:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read create request: %v", err)
			}
			select {
			case calls.created <- body:
			default:
				t.Error("search creation must not be repeated")
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(createBody))
		case r.Method == http.MethodGet && r.URL.Path == job:
			calls.polls.Add(1)
			_, _ = w.Write([]byte(statusBody))
		case r.Method == http.MethodGet && r.URL.Path == job+"/records":
			calls.records.Add(1)
			_, _ = w.Write([]byte(recordsBody))
		case r.Method == http.MethodDelete && r.URL.Path == job:
			calls.deletes.Add(1)
			w.WriteHeader(deleteStatus)
			_, _ = w.Write([]byte(`{"message":"CLEANUP_BODY_MUST_NOT_BE_LOGGED"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			http.NotFound(w, r)
		}
	}))
	return server, calls
}

func testEnvironment(t *testing.T, server *httptest.Server, extra map[string]string) []string {
	t.Helper()
	if extra == nil {
		extra = make(map[string]string)
	}
	dir := t.TempDir()
	sleepDir := filepath.Join(dir, "bin")
	require.NoError(t, os.Mkdir(sleepDir, 0o700))
	// Keep polling and retry tests fast without changing the production delays.
	sleepPath := filepath.Join(sleepDir, "sleep")
	realSleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skipf("Sumo transport tests require sleep: %v", err)
	}
	require.NoError(t, os.WriteFile(sleepPath, []byte("#!/bin/sh\nexec \"$TEST_SUMO_SLEEP\" 0.01\n"), 0o700))
	extra["TEST_SUMO_SLEEP"] = realSleep
	// Freeze only the clock read, keeping real date formatting and arithmetic.
	// The current-time test clears TEST_SUMO_NOW_EPOCH to use the real clock.
	realDate, err := exec.LookPath("date")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(sleepDir, "date"), []byte(`#!/usr/bin/env bash
set -euo pipefail
if [[ "$#" == 2 && "$1" == -u && "$2" == +%s && -n "$TEST_SUMO_NOW_EPOCH" ]]; then
  printf '%s\n' "$TEST_SUMO_NOW_EPOCH"
else
  exec "$TEST_SUMO_DATE" "$@"
fi
`), 0o700))
	extra["TEST_SUMO_DATE"] = realDate
	// Check the independently selected API base before routing to local TLS.
	// Reject every other endpoint without making an external request.
	realCurl, err := exec.LookPath("curl")
	require.NoError(t, err)
	curlPath := filepath.Join(sleepDir, "curl")
	require.NoError(t, os.WriteFile(curlPath, []byte(`#!/usr/bin/env bash
set -euo pipefail
args=("$@")
last=$((${#args[@]} - 1))
if [[ -n "${TEST_SUMO_CURL_CALLS_FILE:-}" ]]; then
  printf 'called\n' >> "$TEST_SUMO_CURL_CALLS_FILE"
fi
case "${args[$last]}" in
  "$TEST_SUMO_EXPECTED_API_BASE/"*)
    args[$last]="${TEST_SUMO_API_BASE}${args[$last]#"$TEST_SUMO_EXPECTED_API_BASE"}"
    ;;
  *) exit 2 ;;
esac
if [[ -n "${TEST_SUMO_CURL_EXIT_ALWAYS:-}" && "${args[$last]}" == *"${TEST_SUMO_CURL_FAIL_URL:-}"* ]]; then
  exit "$TEST_SUMO_CURL_EXIT_ALWAYS"
fi
if [[ -n "${TEST_SUMO_CURL_EXIT_ONCE:-}" && ! -e "$TEST_SUMO_CURL_FAILURE_MARKER" ]]; then
  : > "$TEST_SUMO_CURL_FAILURE_MARKER"
  exit "$TEST_SUMO_CURL_EXIT_ONCE"
fi
exec "$TEST_SUMO_CURL" "${args[@]:0:$last}" --noproxy '*' "${args[$last]}"
`), 0o700))
	extra["TEST_SUMO_CURL"] = realCurl
	extra["TEST_SUMO_CURL_FAILURE_MARKER"] = filepath.Join(sleepDir, "curl-failed-once")
	if extra["TEST_SUMO_JQ_FAILURE"] != "" {
		realJQ, err := exec.LookPath("jq")
		require.NoError(t, err)
		jqPath := filepath.Join(sleepDir, "jq")
		jqWrapper := `#!/usr/bin/env bash
set -euo pipefail
args="$*"
case "${TEST_SUMO_JQ_FAILURE:-}" in
  extract-page|partial-page|empty-page|short-page)
    if [[ "${2:-}" == '.records | map({cluster_id:.map.cluster_id, count:.map.cli_token_issuances})' ]]; then
      case "$TEST_SUMO_JQ_FAILURE" in
        partial-page|short-page)
          "$TEST_SUMO_JQ" -c '.records[:1] | map({cluster_id:.map.cluster_id, count:.map.cli_token_issuances})'
          [[ "$TEST_SUMO_JQ_FAILURE" == short-page ]] && exit 0 ;;
        empty-page) printf '[]'; exit 0 ;;
      esac
      exit 91
    fi ;;
  serialize-page)
    if [[ "${1:-}" == -c && "${2:-}" == '.[]' ]]; then exit 91; fi ;;
  read-warning)
    if [[ "$args" == '-r ((.warning != null) and (.warning != ""))' ]]; then exit 91; fi ;;
  read-record-count)
    if [[ "$args" == *".records | length"* ]]; then exit 91; fi ;;
  sort-records)
    if [[ "$args" == *"sort_by(.cluster_id)"* ]]; then exit 91; fi ;;
  validate-records)
    if [[ "$args" == *"map(.cluster_id) as \$ids"* ]]; then exit 91; fi ;;

esac
exec "$TEST_SUMO_JQ" "$@"
`
		require.NoError(t, os.WriteFile(jqPath, []byte(jqWrapper), 0o700))
		extra["TEST_SUMO_JQ"] = realJQ
	}
	extra["TEST_SUMO_API_BASE"] = server.URL + "/api"
	cert := filepath.Join(dir, "sumo-ca.pem")
	require.NoError(t, os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600))

	for key, value := range map[string]string{
		"CLUSTER_ID":                  localClusterID,
		"SUMO_AUDIT_INDEX":            "rh_rhtap_production_audit",
		"SUMO_API_BASE":               "",
		"TEST_SUMO_EXPECTED_API_BASE": "https://api.sumologic.com/api",
		"TEST_SUMO_NOW_EPOCH":         "1795615565", // 2026-11-25T14:06:05Z
		"SUMO_ACCESS_ID":              "test-id",
		"SUMO_ACCESS_KEY":             "apikey",
		"SUMO_AUTH_CONFIG_FILE":       "",
		"SUMO_CA_CERT_PATH":           cert,
		"SUMO_SEARCH_TIMEOUT_SECONDS": "5",
	} {
		if _, exists := extra[key]; !exists {
			extra[key] = value
		}
	}
	extra["PATH"] = sleepDir + string(os.PathListSeparator) + os.Getenv("PATH")
	if os.Getenv("SEGMENT_BRIDGE_TEST_IMAGE") != "" {
		extra["TEST_SUMO_SLEEP"], extra["TEST_SUMO_DATE"], extra["TEST_SUMO_CURL"] = "/usr/bin/sleep", "/usr/bin/date", "/usr/bin/curl"
		extra["TEST_SUMO_JQ"] = "/usr/bin/jq"
		extra["PATH"] = sleepDir + ":/usr/local/bin:/usr/bin:/bin"
	}
	env := make([]string, 0, len(os.Environ())+len(extra))
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if _, override := extra[key]; !override {
			env = append(env, entry)
		}
	}
	for key, value := range extra {
		env = append(env, key+"="+value)
	}
	return env
}

// runSumoLayer exercises sourceable helpers before the standalone CLI is wired.
func runSumoLayer(t *testing.T, server *httptest.Server, extra map[string]string, body string) ([]byte, []byte, error) {
	t.Helper()
	program := `
set +o xtrace +o verbose
set -o pipefail -o errexit -o nounset
umask "${TEST_SUMO_UMASK:-077}"
source ../scripts/lib/sumo-http.sh
SUMO_API_BASE=https://api.sumologic.com/api
REQUEST_CONNECT_TIMEOUT_SECONDS=10
REQUEST_MAX_TIME_SECONDS=30
MAX_REQUEST_ATTEMPTS=4
SEARCH_DEADLINE_MS=0
HTTP_STATUS=""
RESPONSE_BODY=""
TMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/sumo-helper.XXXXXX")
trap 'rm -rf -- "$TMP_DIR"' EXIT
AUTH_CONFIG_FILE="$TMP_DIR/curl-auth.conf"
if [[ -n "${TEST_SUMO_AUTH_CONFIG_FILE:-}" ]]; then
  AUTH_CONFIG_FILE="$TEST_SUMO_AUTH_CONFIG_FILE"
fi
if [[ "${TEST_SUMO_TRACE:-}" == true ]]; then
  set -o xtrace -o verbose
fi
if [[ "${TEST_SUMO_FAIL_AUTH_WRITE:-}" == true ]]; then
  printf() {
    case "${1:-}" in
      'user = '*) return 1 ;;
    esac
    builtin printf "$@"
  }
fi
if [[ -n "${TEST_SUMO_AUTH_FILE_METADATA:-}${TEST_SUMO_FAIL_STAT:-}" ]]; then
  stat() {
    if [[ "${TEST_SUMO_FAIL_STAT:-}" == directory && "$4" != "$AUTH_CONFIG_FILE" ]] ||
       [[ "${TEST_SUMO_FAIL_STAT:-}" == file && "$4" == "$AUTH_CONFIG_FILE" ]]; then return 1; fi
    if [[ "$#" == 4 && "$1" == -c && "$2" == "%u %a" && "$4" == "$AUTH_CONFIG_FILE" ]]; then
      builtin printf '%s\n' "$TEST_SUMO_AUTH_FILE_METADATA"
      return 0
    fi
    command stat "$@"
  }
fi
configure_sumo_auth
SEARCH_DEADLINE_MS=$(( $(sumo_now_millis) + SUMO_SEARCH_TIMEOUT_SECONDS * 1000 ))
` + body
	driver := filepath.Join(t.TempDir(), fmt.Sprintf("sumo-helper-%x.sh", sha256.Sum256([]byte(program))))
	require.NoError(t, os.WriteFile(driver, []byte("#!/usr/bin/env bash\n"+program), 0o700))
	return runSumoCommand(t, server, extra, driver)
}

func runSumoCommand(t *testing.T, server *httptest.Server, extra map[string]string, script string, args ...string) ([]byte, []byte, error) {
	t.Helper()
	env := testEnvironment(t, server, extra)
	command := script
	if extra["TEST_SUMO_TRACE"] == "true" {
		command, args = "bash", append([]string{"-x", script}, args...)
	} else if coverageDir := os.Getenv("KCOV_OUTPUT_DIR"); coverageDir != "" && os.Getenv("SEGMENT_BRIDGE_TEST_IMAGE") == "" {
		if kcov, err := exec.LookPath("kcov"); err == nil {
			include, err := filepath.Abs("../scripts")
			require.NoError(t, err)
			if !filepath.IsAbs(coverageDir) {
				coverageDir = filepath.Join("..", coverageDir)
			}
			coverageDir, err = filepath.Abs(coverageDir)
			require.NoError(t, err)
			command, args = kcov, append([]string{"--bash-method=DEBUG", "--include-path=" + include, coverageDir, script}, args...)
		}
	}
	cmd := containerfixture.ScriptCommand(t, env, command, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}
