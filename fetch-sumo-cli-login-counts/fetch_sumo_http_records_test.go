package main

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSumoHTTPReportsAuthenticationFailureWithoutLoggingResponseBody(t *testing.T) {
	var requests atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/api/v2/search/jobs" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"RESPONSE_BODY_MUST_NOT_BE_LOGGED"}`))
	}))

	stdout, stderr, err := runSumoLayer(t, server, nil, `http_request POST "$SUMO_API_BASE/v2/search/jobs" "search job creation"; http_status_ok "search job creation" 202`)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "HTTP 401 authentication error")
	require.NotContains(t, string(stderr), "RESPONSE_BODY_MUST_NOT_BE_LOGGED")
	require.NotContains(t, string(stdout), "apikey")
	require.EqualValues(t, 1, requests.Load(), "authentication errors must not be retried")
}

func TestSumoHTTPDoesNotReuseStatusAfterTransportFailure(t *testing.T) {
	var requests atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))

	stdout, stderr, err := runSumoLayer(t, server, nil, `
http_request GET "$SUMO_API_BASE/v2/search/jobs/first" "first request"
http_status_ok "first request" 200
export TEST_SUMO_CURL_EXIT_ONCE=35
if http_request GET "$SUMO_API_BASE/v2/search/jobs/second" "second request"; then exit 1; fi
http_status_ok "second request" 200
`)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "HTTP  after bounded retries")
	require.EqualValues(t, 1, requests.Load())
}

func TestSumoHTTPReportsOverallTimeoutWhenCreateRequestHitsDeadline(t *testing.T) {
	var createCalls atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			createCalls.Add(1)
			w.WriteHeader(http.StatusAccepted)
			w.(http.Flusher).Flush()
			time.Sleep(2 * time.Second)
			_, _ = w.Write([]byte("{\"id\":\"job-request-timeout\"}"))
			return
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))

	stdout, stderr, err := runSumoLayer(t, server, map[string]string{"SUMO_SEARCH_TIMEOUT_SECONDS": "1"}, `http_request POST "$SUMO_API_BASE/v2/search/jobs" "search job creation"; http_status_ok "search job creation" 202`)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "SUMO_SEARCH_TIMEOUT_SECONDS")
	require.EqualValues(t, 1, createCalls.Load())
}

func TestSumoHTTPDoesNotFollowRedirects(t *testing.T) {
	var redirectedCalls atomic.Int32
	redirectTarget := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectedCalls.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Errorf("credentials reached a redirect target")
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"id":"redirected-job"}`))
	}))
	defer redirectTarget.Close()

	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v2/search/jobs" {
			http.Redirect(w, r, redirectTarget.URL+"/api/v2/search/jobs", http.StatusTemporaryRedirect)
			return
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))

	stdout, stderr, err := runSumoLayer(t, server, nil, `http_request POST "$SUMO_API_BASE/v2/search/jobs" "search job creation"; http_status_ok "search job creation" 202`)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "redirects are not followed")
	require.Zero(t, redirectedCalls.Load())
}

func TestSumoHTTPRetriesThrottledAndTransientHTTPResponses(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
			var calls atomic.Int32
			server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != method {
					t.Errorf("unexpected method %s", r.Method)
				}
				if calls.Add(1) == 1 {
					w.WriteHeader(status)
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			stdout, stderr, err := runSumoLayer(t, server, nil, `http_request `+method+` "$SUMO_API_BASE/v2/search/jobs/job" "transport"; http_status_ok "transport" 200; response_jq -e ' .ok == true ' >/dev/null`)
			require.NoError(t, err, "%s", stderr)
			require.Empty(t, stdout)
			require.Empty(t, stderr)
			require.EqualValues(t, 2, calls.Load())
		}
	}
}

func TestSumoHTTPCredentialsStayPrivateUnderTracing(t *testing.T) {
	id, key := `private-"id\\`, `private-"key\\`
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotID, gotKey, ok := r.BasicAuth()
		if !ok || gotID != id || gotKey != key {
			t.Error("escaped credentials were not transmitted correctly")
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"PRIVATE_API_BODY"}`))
	}))
	tmpDir := t.TempDir()
	stdout, stderr, err := runSumoLayer(t, server, map[string]string{
		"SUMO_ACCESS_ID": id, "SUMO_ACCESS_KEY": key,
		"TEST_SUMO_TRACE": "true", "TMPDIR": tmpDir,
	}, `
[[ $(stat -c %a "$AUTH_CONFIG_FILE") == 600 ]]
[[ ! -v SUMO_ACCESS_ID && ! -v SUMO_ACCESS_KEY ]]
set -o xtrace -o verbose
http_request POST "$SUMO_API_BASE/v2/search/jobs" "search job creation"
set -o xtrace -o verbose
response_jq -r '.message' >/dev/null
http_status_ok "search job creation" 202
`)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "HTTP 401")
	for _, secret := range []string{id, key, "PRIVATE_API_BODY"} {
		require.NotContains(t, string(stderr), secret)
	}
	files, err := os.ReadDir(tmpDir)
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestSumoHTTPEscapesNewlinesInCredentials(t *testing.T) {
	id, key := "private-id\nwith-newline\n", "private-key\rwith-carriage-return\n"
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotID, gotKey, ok := r.BasicAuth()
		if !ok || gotID != id || gotKey != key {
			t.Error("line-break credentials were not transmitted correctly")
		}
		w.WriteHeader(http.StatusOK)
	}))

	stdout, stderr, err := runSumoLayer(t, server, map[string]string{
		"SUMO_ACCESS_ID": id, "SUMO_ACCESS_KEY": key,
	}, `http_request GET "$SUMO_API_BASE/v2/search/jobs/job" "search job status"
http_status_ok "search job status" 200`)
	require.NoError(t, err, "%s", stderr)
	require.Empty(t, stdout)
	require.Empty(t, stderr)
}

func TestSumoHTTPCreatesAuthConfigWithRestrictivePermissions(t *testing.T) {
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	stdout, stderr, err := runSumoLayer(t, server, map[string]string{"TEST_SUMO_UMASK": "000"}, `
[[ $(stat -c %a "$AUTH_CONFIG_FILE") == 600 ]]
http_request GET "$SUMO_API_BASE/v2/search/jobs/job" "search job status"
http_status_ok "search job status" 200
`)
	require.NoError(t, err, "%s", stderr)
	require.Empty(t, stdout)
	require.Empty(t, stderr)
}

func TestSumoHTTPRejectsUnsafeAuthConfigDestinations(t *testing.T) {
	for _, test := range []struct {
		name        string
		mode        os.FileMode
		missingDir  bool
		preexisting bool
		symlink     bool
		metadata    string
		failWrite   bool
		statFailure string
		want        string
	}{
		{name: "missing directory", mode: 0o700, missingDir: true, want: "private directory"},
		{name: "shared directory", mode: 0o755, want: "private directory"},
		{name: "existing readable file", mode: 0o700, preexisting: true, want: "already exists"},
		{name: "existing symlink", mode: 0o700, symlink: true, want: "already exists"},
		{name: "wrong owner", mode: 0o700, metadata: strconv.Itoa(os.Geteuid()+1) + " 600", want: "must be private and owned"},
		{name: "group readable", mode: 0o700, metadata: strconv.Itoa(os.Geteuid()) + " 640", want: "must be private and owned"},
		{name: "partial write", mode: 0o700, failWrite: true, want: "could not securely create Sumo auth config"},
		{name: "unreadable directory metadata", mode: 0o700, statFailure: "directory", want: "could not verify Sumo auth config directory"},
		{name: "unreadable file metadata", mode: 0o700, statFailure: "file", want: "could not verify Sumo auth config file"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.Chmod(dir, test.mode))
			path := dir + "/curl-auth.conf"
			if test.missingDir {
				path = dir + "/missing/curl-auth.conf"
			}
			if test.preexisting {
				require.NoError(t, os.WriteFile(path, []byte("existing-readable-config\n"), 0o644))
			}
			if test.symlink {
				target := path + ".target"
				require.NoError(t, os.WriteFile(target, []byte("existing-readable-config\n"), 0o644))
				require.NoError(t, os.Symlink(target, path))
			}
			server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("unsafe auth config must fail before making a request")
			}))
			extra := map[string]string{
				"TEST_SUMO_AUTH_CONFIG_FILE": path, "TEST_SUMO_UMASK": "000", "TEST_SUMO_FAIL_STAT": test.statFailure,
			}
			if test.metadata != "" {
				extra["TEST_SUMO_AUTH_FILE_METADATA"] = test.metadata
			}
			if test.failWrite {
				extra["TEST_SUMO_FAIL_AUTH_WRITE"] = "true"
			}
			stdout, stderr, err := runSumoLayer(t, server, extra, "")
			require.Error(t, err)
			require.Empty(t, stdout)
			require.Contains(t, string(stderr), test.want)
			if test.metadata != "" || test.failWrite || test.statFailure != "" {
				_, statErr := os.Lstat(path)
				require.ErrorIs(t, statErr, os.ErrNotExist, "incomplete credential files must be removed")
			}
			if test.preexisting || test.symlink {
				target := path
				if test.symlink {
					target += ".target"
				}
				data, readErr := os.ReadFile(target)
				require.NoError(t, readErr)
				require.Equal(t, "existing-readable-config\n", string(data))
			}
		})
	}
}

func TestSumoHTTPAppliesRetryPolicyAndReportsErrors(t *testing.T) {
	for _, test := range []struct {
		method   string
		status   int
		calls    int32
		deadline string
		want     string
	}{
		{http.MethodGet, http.StatusForbidden, 1, "", "HTTP 403 authorization error"},
		{http.MethodGet, http.StatusServiceUnavailable, 4, "", "HTTP 503 after bounded retries"},
		{http.MethodGet, http.StatusServiceUnavailable, 4, "SEARCH_DEADLINE_MS=0\n", "HTTP 503 after bounded retries"},
		{http.MethodPost, http.StatusServiceUnavailable, 1, "", "HTTP 503 after bounded retries"},
		{http.MethodPost, http.StatusTooManyRequests, 1, "", "HTTP 429 after bounded retries"},
		{http.MethodGet, http.StatusTooManyRequests, 4, "", "HTTP 429 after bounded retries"},
		{http.MethodDelete, http.StatusTooManyRequests, 4, "", "HTTP 429 after bounded retries"},
	} {
		var calls atomic.Int32
		server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(test.status)
		}))
		stdout, stderr, err := runSumoLayer(t, server, nil, test.deadline+`http_request `+test.method+` "$SUMO_API_BASE/v2/search/jobs/job" "search job status"
http_status_ok "search job status" 200`)
		require.Error(t, err)
		require.Empty(t, stdout)
		require.Contains(t, string(stderr), test.want)
		require.Equal(t, test.calls, calls.Load())
	}
}

func TestSumoHTTPBypassesInheritedProxies(t *testing.T) {
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	stdout, stderr, err := runSumoLayer(t, server, map[string]string{
		"HTTPS_PROXY": "http://127.0.0.1:1", "https_proxy": "http://127.0.0.1:1",
		"ALL_PROXY": "http://127.0.0.1:1", "all_proxy": "http://127.0.0.1:1",
		"NO_PROXY": "", "no_proxy": "",
	}, `http_request GET "$SUMO_API_BASE/v2/search/jobs/job" "transport"; http_status_ok "transport" 200`)
	require.NoError(t, err, "%s", stderr)
	require.Empty(t, stdout)
}

func TestSumoHTTPDoesNotRetryPermanentTLSFailures(t *testing.T) {
	for _, test := range []struct {
		method string
		tries  string
	}{
		{http.MethodPost, "1"},
		{http.MethodGet, "1"},
	} {
		server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("untrusted TLS connection must not send a request")
		}))
		stdout, stderr, err := runSumoLayer(t, server, nil,
			`unset SUMO_CA_CERT_PATH
http_request `+test.method+` "$SUMO_API_BASE/v2/search/jobs/job" "transport"`)
		require.Error(t, err)
		require.Empty(t, stdout)
		require.Contains(t, string(stderr), "failed after "+test.tries+" attempt(s)")
	}
}

func TestSumoHTTPDoesNotRetryTransientPostFailure(t *testing.T) {
	server := newSumoTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the injected connection failure must not be retried")
	}))
	stdout, stderr, err := runSumoLayer(t, server, map[string]string{"TEST_SUMO_CURL_EXIT_ONCE": "7"},
		`http_request POST "$SUMO_API_BASE/v2/search/jobs" "creation"`)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "after 1 attempt(s) (curl exit 7)")
}

func TestSumoHTTPRetriesTransientCurlFailuresWithoutDeadline(t *testing.T) {
	var requests atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	stdout, stderr, err := runSumoLayer(t, server, map[string]string{"TEST_SUMO_CURL_EXIT_ONCE": "7"}, `
SEARCH_DEADLINE_MS=0
http_request GET "$SUMO_API_BASE/v2/search/jobs/job" "search job status"
http_status_ok "search job status" 200
`)
	require.NoError(t, err, "%s", stderr)
	require.Empty(t, stdout)
	require.Empty(t, stderr)
	require.EqualValues(t, 1, requests.Load(), "the first failed connect must be retried")
}

func TestSumoHTTPStopsRetriesWhenDeadlineExpiresBeforeBackoff(t *testing.T) {
	for _, test := range []struct {
		exit, clockCalls string
		requests         int32
	}{
		{"7", "2", 0}, {"", "1", 1},
	} {
		var requests atomic.Int32
		server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		stdout, stderr, err := runSumoLayer(t, server, map[string]string{
			"TEST_SUMO_CURL_EXIT_ONCE": test.exit, "TEST_SUMO_CLOCK_CALLS_BEFORE_EXPIRY": test.clockCalls,
		}, `
clock_file="$TMP_DIR/clock-calls"
sumo_now_millis() {
  local calls=0
  [[ ! -f "$clock_file" ]] || calls=$(<"$clock_file")
  calls=$((calls + 1))
  printf '%s' "$calls" > "$clock_file"
  if ((calls <= TEST_SUMO_CLOCK_CALLS_BEFORE_EXPIRY)); then printf 1000; else printf 2000; fi
}
SEARCH_DEADLINE_MS=2000
http_request GET "$SUMO_API_BASE/v2/search/jobs/job" "search job status"
`)
		require.Error(t, err)
		require.Empty(t, stdout)
		require.Contains(t, string(stderr), "SUMO_SEARCH_TIMEOUT_SECONDS")
		require.Equal(t, test.requests, requests.Load())
	}
}

func TestSumoHTTPSkipsRetryWhenDeadlineWasAlreadyElapsed(t *testing.T) {
	server := newSumoTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("an already expired deadline must not make a request")
	}))
	stdout, stderr, err := runSumoLayer(t, server, nil, `
SEARCH_DEADLINE_MS=$(( $(sumo_now_millis) - 1 ))
if sleep_before_retry 1; then exit 1; fi
`)
	require.NoError(t, err, "%s", stderr)
	require.Empty(t, stdout)
	require.Empty(t, stderr)
}

func TestSumoHTTPStopsBeforeRequestWhenDeadlineHasElapsed(t *testing.T) {
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("expired search must not make an HTTP request")
	}))
	stdout, stderr, err := runSumoLayer(t, server, nil, `
	SEARCH_DEADLINE_MS=$(( $(sumo_now_millis) - 1 ))
http_request GET "$SUMO_API_BASE/v2/search/jobs/job" "search job status"
`)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "SUMO_SEARCH_TIMEOUT_SECONDS")
}

func TestSumoHTTPCapsRequestsAtSubsecondDeadline(t *testing.T) {
	server := newSumoTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the request spy must not contact the server")
	}))
	stdout, stderr, err := runSumoLayer(t, server, nil, `
sumo_now_millis() { printf 1000; }
SEARCH_DEADLINE_MS=1350
curl() {
  while (($#)); do
    if [[ "$1" == --max-time ]]; then printf '%s' "$2" > "$TMP_DIR/max-time"; fi
    shift
  done
  return 35
}
if http_request GET "$SUMO_API_BASE/v2/search/jobs/job" "transport"; then exit 1; fi
[[ $(<"$TMP_DIR/max-time") == 0.350 ]]
`)
	require.NoError(t, err, "%s", stderr)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "curl exit 35")
}

func TestSumoHTTPTransmitsJSONRequestFile(t *testing.T) {
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["query"] != "aggregate" {
			t.Error("JSON request body was not transmitted")
		}
		if r.Header.Get("Content-Type") != "application/json" {
			t.Error("missing JSON content type")
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	stdout, stderr, err := runSumoLayer(t, server, nil, `
printf '{"query":"aggregate"}' > "$TMP_DIR/request.json"
http_request POST "$SUMO_API_BASE/v2/search/jobs" "search job creation" "$TMP_DIR/request.json"
http_status_ok "search job creation" 202
`)
	require.NoError(t, err, "%s", stderr)
	require.Empty(t, stdout)
	require.Empty(t, stderr)
}
