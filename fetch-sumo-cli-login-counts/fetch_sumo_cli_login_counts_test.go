package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFetcherIgnoresWindowBoundariesFromEnvironment(t *testing.T) {
	var postCalls atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/search/jobs":
			postCalls.Add(1)
			var body struct {
				From string `json:"from"`
				To   string `json:"to"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode search request: %v", err)
			}
			if body.From != windowStart || body.To != windowEnd {
				t.Errorf("unexpected window boundaries: from=%q to=%q", body.From, body.To)
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"job-env-window"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-env-window":
			_, _ = w.Write([]byte(`{"state":"DONE GATHERING RESULTS","recordCount":0,"pendingWarnings":[],"pendingErrors":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-env-window/records":
			_, _ = w.Write([]byte(`{"fields":[],"records":[]}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v2/search/jobs/job-env-window":
			_, _ = w.Write([]byte(`{"jobId":"job-env-window"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			http.NotFound(w, r)
		}
	}))

	stdout, stderr, err := runFetcher(t, server, map[string]string{
		"SUMO_WINDOW_START": "2000-01-01T00:00:00Z",
		"SUMO_WINDOW_END":   "2000-01-01T01:00:00Z",
	})
	require.NoError(t, err, "fetcher failed: %s", stderr)
	require.Empty(t, stderr)
	require.Empty(t, stdout)
	require.EqualValues(t, 1, postCalls.Load())
}

func TestFetcherUsesFixedAPIBaseDespiteEnvironmentOverride(t *testing.T) {
	var createCalls, deleteCalls atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/search/jobs":
			createCalls.Add(1)
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"job-fixed-api"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-fixed-api":
			_, _ = w.Write([]byte(`{"state":"DONE GATHERING RESULTS","recordCount":0}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v2/search/jobs/job-fixed-api":
			deleteCalls.Add(1)
			_, _ = w.Write([]byte(`{"jobId":"job-fixed-api"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))

	stdout, stderr, err := runFetcher(t, server, map[string]string{
		"SUMO_API_BASE": "https://unexpected.invalid/api",
	})
	require.NoError(t, err, "fetcher failed: %s", stderr)
	require.Empty(t, stdout)
	require.Empty(t, stderr)
	require.EqualValues(t, 1, createCalls.Load())
	require.EqualValues(t, 1, deleteCalls.Load())
}

func TestFetcherUsesCurrentFourHourWindow(t *testing.T) {
	before := time.Now().UTC().Truncate(time.Second)
	var requestBody struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/search/jobs":
			if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
				t.Errorf("decode search request: %v", err)
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"job-default-window"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-default-window":
			_, _ = w.Write([]byte(`{"state":"DONE GATHERING RESULTS","recordCount":0,"pendingWarnings":[],"pendingErrors":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-default-window/records":
			_, _ = w.Write([]byte(`{"fields":[],"records":[]}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v2/search/jobs/job-default-window":
			_, _ = w.Write([]byte(`{"jobId":"job-default-window"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			http.NotFound(w, r)
		}
	}))

	stdout, stderr, err := runFetcher(t, server, map[string]string{
		"TEST_SUMO_NOW_EPOCH": "",
	})
	require.NoError(t, err, "fetcher failed: %s", stderr)
	require.Empty(t, stderr)
	require.Empty(t, stdout)

	end, err := time.Parse(time.RFC3339, requestBody.To)
	require.NoError(t, err)
	start, err := time.Parse(time.RFC3339, requestBody.From)
	require.NoError(t, err)
	after := time.Now().UTC().Truncate(time.Second)
	require.False(t, end.Before(before), "window should end at invocation time")
	require.False(t, end.After(after), "window should not end in the future")
	require.Equal(t, 4*time.Hour, end.Sub(start), "window must cover exactly four hours")
}

func TestFetcherRejectsWindowFlagsBeforeMakingRequests(t *testing.T) {
	var requests atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))

	for _, flag := range []string{"--start", "--end"} {
		t.Run(flag, func(t *testing.T) {
			args := []string{"--start", windowStart, "--end", windowEnd}
			if flag == "--end" {
				args = []string{"--end", windowEnd, "--start", windowStart}
			}
			stdout, stderr, err := runFetcher(t, server, nil, args...)
			require.Error(t, err)
			require.Empty(t, stdout)
			require.Contains(t, string(stderr), "unknown argument")
		})
	}
	require.Zero(t, requests.Load(), "removed window flags must be rejected before network access")
}

func TestFetcherReportsAuthenticationFailureWithoutLoggingResponseBody(t *testing.T) {
	var requests atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/api/v2/search/jobs" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"RESPONSE_BODY_MUST_NOT_BE_LOGGED"}`))
	}))

	stdout, stderr, err := runFetcher(t, server, nil)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "HTTP 401 authentication error")
	require.NotContains(t, string(stderr), "RESPONSE_BODY_MUST_NOT_BE_LOGGED")
	require.NotContains(t, string(stdout), "apikey")
	require.EqualValues(t, 1, requests.Load(), "authentication errors must not be retried")
}

func TestFetcherDoesNotExposeSecretsWhenTracingIsEnabled(t *testing.T) {
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"PRIVATE_API_BODY"}`))
	}))
	cmd := exec.Command("bash", "-x", "../scripts/fetch-sumo-cli-login-counts.sh")
	cmd.Env = testEnvironment(t, server, map[string]string{
		"SUMO_ACCESS_ID":  "PRIVATE_ACCESS_ID",
		"SUMO_ACCESS_KEY": "PRIVATE_ACCESS_KEY",
	})
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	require.Error(t, cmd.Run())
	require.Empty(t, stdout.String())
	require.Contains(t, stderr.String(), "HTTP 401")
	for _, private := range []string{"PRIVATE_ACCESS_ID", "PRIVATE_ACCESS_KEY", "PRIVATE_API_BODY"} {
		require.NotContains(t, stderr.String(), private)
	}
}

func runFetcher(t *testing.T, server *httptest.Server, extra map[string]string, args ...string) ([]byte, []byte, error) {
	t.Helper()
	cmd := sumoCommand(t, "../scripts/fetch-sumo-cli-login-counts.sh", args...)
	cmd.Env = testEnvironment(t, server, extra)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func TestFetcherRejectsInvalidConfigurationBeforeNetworkAccess(t *testing.T) {
	var calls atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "unexpected network request", http.StatusInternalServerError)
	}))
	for _, env := range []map[string]string{
		{"SUMO_ACCESS_ID": ""}, {"SUMO_ACCESS_KEY": ""},
		{"SUMO_ACCESS_ID": "unsafe\nid"}, {"SUMO_ACCESS_KEY": "unsafe\rkey"},
		{"SUMO_SEARCH_TIMEOUT_SECONDS": "0"}, {"SUMO_SEARCH_TIMEOUT_SECONDS": "86401"},
		{"SUMO_RECORDS_PAGE_SIZE": "01"}, {"SUMO_RECORDS_PAGE_SIZE": "10001"},
		{"SUMO_CA_CERT_PATH": "/nonexistent/sumo-ca.pem"},
	} {
		stdout, stderr, err := runFetcher(t, server, env)
		require.Error(t, err)
		require.Empty(t, stdout)
		require.Contains(t, string(stderr), "ERROR fetch-sumo-cli-login-counts.sh:")
	}
	require.Zero(t, calls.Load())
	stdout, stderr, err := runFetcher(t, server, map[string]string{"SUMO_ACCESS_ID": "", "SUMO_ACCESS_KEY": ""}, "--help")
	require.NoError(t, err)
	require.Contains(t, string(stdout), "Usage:")
	require.Empty(t, stderr)
}
