package main

import (
	"encoding/json"
	"net/http"
	"os"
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
	var createCalls atomic.Int32
	var statusCalls atomic.Int32
	var recordsCalls atomic.Int32
	var deleteCalls atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/search/jobs":
			if createCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"job-retry"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-retry":
			if statusCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"state":"DONE GATHERING RESULTS","recordCount":1,"pendingWarnings":[],"pendingErrors":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-retry/records":
			if recordsCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"fields":[],"records":[{"map":{"cluster_id":"uuid-retry","cli_token_issuances":"4"}}]}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v2/search/jobs/job-retry":
			if deleteCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"jobId":"job-retry"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))

	stdout, stderr, err := runSumoLayer(t, server, nil, `http_request POST "$SUMO_API_BASE/v2/search/jobs" "search job creation"
http_status_ok "search job creation" 202
http_request GET "$SUMO_API_BASE/v2/search/jobs/job-retry" "search job status"
http_status_ok "search job status" 200
http_request GET "$SUMO_API_BASE/v2/search/jobs/job-retry/records" "aggregate records page"
http_status_ok "aggregate records page" 200
response_jq -r '.records[0].map.cli_token_issuances'
http_request DELETE "$SUMO_API_BASE/v2/search/jobs/job-retry" "search job cleanup"
http_status_ok "search job cleanup" 200`)
	require.NoError(t, err, "fetcher failed: %s", stderr)
	require.Empty(t, stderr)
	require.Equal(t, "4\n", string(stdout))
	require.EqualValues(t, 2, createCalls.Load())
	require.EqualValues(t, 2, statusCalls.Load())
	require.EqualValues(t, 2, recordsCalls.Load())
	require.EqualValues(t, 2, deleteCalls.Load())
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
		want        string
	}{
		{name: "missing directory", mode: 0o700, missingDir: true, want: "private directory"},
		{name: "shared directory", mode: 0o755, want: "private directory"},
		{name: "existing readable file", mode: 0o700, preexisting: true, want: "already exists"},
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
			server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("unsafe auth config must fail before making a request")
			}))
			stdout, stderr, err := runSumoLayer(t, server, map[string]string{
				"TEST_SUMO_AUTH_CONFIG_FILE": path, "TEST_SUMO_UMASK": "000",
			}, "")
			require.Error(t, err)
			require.Empty(t, stdout)
			require.Contains(t, string(stderr), test.want)
			if test.preexisting {
				data, readErr := os.ReadFile(path)
				require.NoError(t, readErr)
				require.Equal(t, "existing-readable-config\n", string(data))
			}
		})
	}
}

func TestSumoHTTPReportsAuthConfigWriteFailure(t *testing.T) {
	server := newSumoTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("auth config write failure must happen before a request")
	}))
	stdout, stderr, err := runSumoLayer(t, server, map[string]string{"TEST_SUMO_FAIL_AUTH_WRITE": "true"}, "")
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "could not securely create Sumo auth config")
}

func TestSumoHTTPBoundsRetriesAndReportsAuthorizationErrors(t *testing.T) {
	for _, test := range []struct {
		status int
		calls  int32
		want   string
	}{
		{http.StatusForbidden, 1, "HTTP 403 authorization error"},
		{http.StatusServiceUnavailable, 4, "HTTP 503 after bounded retries"},
	} {
		var calls atomic.Int32
		server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(test.status)
		}))
		stdout, stderr, err := runSumoLayer(t, server, nil, `
http_request GET "$SUMO_API_BASE/v2/search/jobs/job" "search job status"
http_status_ok "search job status" 200
`)
		require.Error(t, err)
		require.Empty(t, stdout)
		require.Contains(t, string(stderr), test.want)
		require.Equal(t, test.calls, calls.Load())
	}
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
		stdout, stderr, err := runSumoLayer(t, server, map[string]string{"SUMO_CA_CERT_PATH": ""},
			`http_request `+test.method+` "$SUMO_API_BASE/v2/search/jobs/job" "transport"`)
		require.Error(t, err)
		require.Empty(t, stdout)
		require.Contains(t, string(stderr), "failed after "+test.tries+" attempt(s)")
	}
}

func TestSumoHTTPRetriesTransientCurlFailures(t *testing.T) {
	var requests atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	stdout, stderr, err := runSumoLayer(t, server, map[string]string{"TEST_SUMO_CURL_EXIT_ONCE": "7"}, `
http_request GET "$SUMO_API_BASE/v2/search/jobs/job" "search job status"
http_status_ok "search job status" 200
`)
	require.NoError(t, err, "%s", stderr)
	require.Empty(t, stdout)
	require.Empty(t, stderr)
	require.EqualValues(t, 1, requests.Load(), "the first failed connect must be retried")
}

func TestSumoHTTPStopsCurlRetriesWhenDeadlineExpiresBeforeBackoff(t *testing.T) {
	var requests atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	stdout, stderr, err := runSumoLayer(t, server, map[string]string{
		"TEST_SUMO_CURL_EXIT_ONCE": "7", "TEST_SUMO_CLOCK_CALLS_BEFORE_EXPIRY": "2",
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
	require.EqualValues(t, 0, requests.Load(), "the transient connect failure occurs before the server")
}

func TestSumoHTTPStopsStatusRetriesWhenDeadlineExpiresBeforeBackoff(t *testing.T) {
	var requests atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	stdout, stderr, err := runSumoLayer(t, server, map[string]string{"TEST_SUMO_CLOCK_CALLS_BEFORE_EXPIRY": "1"}, `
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
	require.EqualValues(t, 1, requests.Load())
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
	requestDone := make(chan time.Duration, 1)
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		requestDone <- time.Since(started)
	}))
	started := time.Now()
	stdout, stderr, err := runSumoLayer(t, server, nil, `
SEARCH_DEADLINE_MS=$(( $(sumo_now_millis) + 350 ))
http_request GET "$SUMO_API_BASE/v2/search/jobs/job" "search job status"
`)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "SUMO_SEARCH_TIMEOUT_SECONDS")
	require.Less(t, time.Since(started), time.Second)
	select {
	case elapsed := <-requestDone:
		require.Less(t, elapsed, time.Second)
	case <-time.After(time.Second):
		t.Fatal("curl did not stop when the subsecond deadline expired")
	}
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
