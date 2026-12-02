package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func newSumoTestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	server.Listener = listener
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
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
	require.NoError(t, os.WriteFile(sleepPath, []byte("#!/bin/sh\nexec /usr/bin/sleep 0.01\n"), 0o700))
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
	// Route only the production API origin to the local TLS server. Keep the
	// production script unchanged and reject any other origin before networking.
	realCurl, err := exec.LookPath("curl")
	require.NoError(t, err)
	curlPath := filepath.Join(sleepDir, "curl")
	require.NoError(t, os.WriteFile(curlPath, []byte(`#!/usr/bin/env bash
set -euo pipefail
args=("$@")
last=$((${#args[@]} - 1))
if [[ -n "${TEST_SUMO_CURL_EXIT_ALWAYS:-}" && "${args[$last]}" == *"${TEST_SUMO_CURL_FAIL_URL:-}"* ]]; then
  exit "$TEST_SUMO_CURL_EXIT_ALWAYS"
fi
if [[ -n "${TEST_SUMO_CURL_EXIT_ONCE:-}" && ! -e "$TEST_SUMO_CURL_FAILURE_MARKER" ]]; then
  : > "$TEST_SUMO_CURL_FAILURE_MARKER"
  exit "$TEST_SUMO_CURL_EXIT_ONCE"
fi
case "${args[$last]}" in
  https://api.sumologic.com/api/*)
    args[$last]="${TEST_SUMO_API_BASE}${args[$last]#https://api.sumologic.com/api}"
    ;;
  *) exit 2 ;;
esac
exec "$TEST_SUMO_CURL" "${args[@]}"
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
    if [[ "${2:-}" == '.records[] | [.map.cluster_id, .map.cli_token_issuances] | @json | @base64' ]]; then
      case "$TEST_SUMO_JQ_FAILURE" in
        partial-page|short-page)
          "$TEST_SUMO_JQ" -r '.records[:1][] | [.map.cluster_id, .map.cli_token_issuances] | @json | @base64'
          [[ "$TEST_SUMO_JQ_FAILURE" == short-page ]] && exit 0
          ;;
        empty-page) exit 0 ;;
      esac
      exit 91
    fi
    ;;
  read-job-id)
    if [[ "${2:-}" == '.id' ]]; then exit 91; fi
    ;;
  read-create-warning)
    if [[ "${2:-}" == 'if .warning == null then false else (.warning != "") end' ]]; then exit 91; fi
    ;;
  read-job-state)
    if [[ "${2:-}" == '.state' ]]; then exit 91; fi
    ;;
  read-job-warnings)
    if [[ "$args" == *'((.pendingWarnings // []) | length > 0)'* ]]; then exit 91; fi
    ;;
  decode-record)
    if [[ "$args" == *"@base64d"* ]]; then exit 91; fi
    ;;
  extract-cluster)
    if [[ "$args" == *".[0] | strings"* ]]; then exit 91; fi
    ;;
  extract-count)
    if [[ "$args" == *".[1] | strings"* ]]; then exit 91; fi
    ;;
  serialize-record)
    if [[ "$args" == *"{cluster_id:"* ]]; then exit 91; fi
    ;;
  read-warning)
    if [[ "$args" == '-r ((.warning != null) and (.warning != ""))' ]]; then exit 91; fi
    ;;
  read-record-count)
    if [[ "$args" == *".records | length"* ]]; then exit 91; fi
    ;;
  sort-records)
    if [[ "$args" == *"sort_by(.cluster_id)"* ]]; then exit 91; fi
    ;;
  decode-sorted-record)
    if [[ "$args" == *"@base64d"* ]]; then
      if [[ -e "$TEST_SUMO_JQ_FAILURE_MARKER" ]]; then exit 91; fi
      : > "$TEST_SUMO_JQ_FAILURE_MARKER"
    fi
    ;;
  encode-cluster)
    if [[ "${1:-}" == "-c" && "${2:-}" == ".cluster_id" ]]; then exit 91; fi
    ;;
  read-validated-count)
    if [[ "${1:-}" == "-er" && "${2:-}" == ".count | strings" ]]; then exit 91; fi
    ;;
esac
exec "$TEST_SUMO_JQ" "$@"
`
		require.NoError(t, os.WriteFile(jqPath, []byte(jqWrapper), 0o700))
		extra["TEST_SUMO_JQ"] = realJQ
		extra["TEST_SUMO_JQ_FAILURE_MARKER"] = filepath.Join(sleepDir, "jq-failure-marker")
	}
	extra["TEST_SUMO_API_BASE"] = server.URL + "/api"
	cert := filepath.Join(dir, "sumo-ca.pem")
	require.NoError(t, os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600))

	for key, value := range map[string]string{
		"TEST_SUMO_NOW_EPOCH":         "1795615565", // 2026-11-25T14:06:05Z
		"SUMO_ACCESS_ID":              "test-id",
		"SUMO_ACCESS_KEY":             "apikey",
		"SUMO_CA_CERT_PATH":           cert,
		"SUMO_SEARCH_TIMEOUT_SECONDS": "5",
	} {
		if _, exists := extra[key]; !exists {
			extra[key] = value
		}
	}
	extra["PATH"] = sleepDir + string(os.PathListSeparator) + os.Getenv("PATH")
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
configure_sumo_auth
SEARCH_DEADLINE_MS=$(( $(sumo_now_millis) + SUMO_SEARCH_TIMEOUT_SECONDS * 1000 ))
` + body
	args := []string{"-c", program}
	if extra["TEST_SUMO_TRACE"] == "true" {
		args = append([]string{"-x"}, args...)
	}
	cmd := exec.Command("bash", args...)
	if extra["TEST_SUMO_TRACE"] != "true" {
		// kcov identifies reports by driver name. Keep different programs
		// separate so search-only tests cannot replace aggregate coverage.
		driver := filepath.Join(t.TempDir(), fmt.Sprintf("sumo-helper-%x.sh", sha256.Sum256([]byte(program))))
		require.NoError(t, os.WriteFile(driver, []byte("#!/usr/bin/env bash\n"+program), 0o700))
		cmd = sumoCommand(t, driver)
	}
	cmd.Env = testEnvironment(t, server, extra)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// sumoCommand instruments the standalone CLI and sourced helpers when CI
// requests shell coverage. Container-mode CI still exercises this utility on
// the host because it is deliberately absent from the production image.
func sumoCommand(t *testing.T, script string, args ...string) *exec.Cmd {
	t.Helper()
	coverageDir := os.Getenv("KCOV_OUTPUT_DIR")
	if coverageDir == "" {
		return exec.Command(script, args...)
	}
	kcov, err := exec.LookPath("kcov")
	if err != nil {
		return exec.Command(script, args...)
	}
	if !filepath.IsAbs(coverageDir) {
		coverageDir = filepath.Join("..", coverageDir)
	}
	include, err := filepath.Abs("../scripts")
	require.NoError(t, err)
	kcovArgs := append([]string{"--bash-method=DEBUG", "--include-path=" + include, coverageDir, script}, args...)
	return exec.Command(kcov, kcovArgs...)
}
