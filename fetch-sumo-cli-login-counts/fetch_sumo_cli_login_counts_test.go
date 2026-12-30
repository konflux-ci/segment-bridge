package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFetcherRejectsInvalidScopeBeforeNetworkAccess(t *testing.T) {
	var requests atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	for name, values := range map[string][]string{
		"CLUSTER_ID":       {"", "anonymous", "cluster-name", localClusterID + "\n", localClusterID + "\r", `" | count`, strings.Repeat("1", 36)},
		"SUMO_AUDIT_INDEX": {"", "*", `rh_*`, `a" | count`, "audit\n", "audit\r", "audit name", ".audit", strings.Repeat("a", 129)},
	} {
		for _, value := range values {
			t.Run(name+"="+value, func(t *testing.T) {
				stdout, stderr, err := runFetcher(t, server, map[string]string{name: value})
				require.Error(t, err)
				require.Empty(t, stdout)
				require.Contains(t, string(stderr), name)
			})
		}
	}
	require.Zero(t, requests.Load())
}

func TestFetcherScopesSearchToConfiguredClusterAndIndex(t *testing.T) {
	for _, tc := range []struct{ index, clusterID string }{
		{"rh_rhtap_production_audit", localClusterID},
		{"rh_rhtap_stage_audit", "22222222-2222-4222-8222-222222222222"},
	} {
		t.Run(tc.index, func(t *testing.T) {
			server, calls := newSumoJobServer(t, "", "", "", http.StatusOK)
			stdout, stderr, err := runFetcher(t, server, map[string]string{
				"CLUSTER_ID": tc.clusterID, "SUMO_AUDIT_INDEX": tc.index,
			})
			require.NoError(t, err, "%s", stderr)
			require.Empty(t, stdout)
			require.Empty(t, stderr)
			var body struct {
				Query               string `json:"query"`
				RequiresRawMessages string `json:"requiresRawMessages"`
			}
			require.NoError(t, json.Unmarshal(<-calls.created, &body))
			want := strings.ReplaceAll(baselineQuery, "rh_rhtap_production_audit", tc.index)
			want = strings.ReplaceAll(want, localClusterID, tc.clusterID)
			require.Equal(t, want, queryWithoutComments(body.Query))
			require.Equal(t, "false", body.RequiresRawMessages)
			require.EqualValues(t, 1, calls.deletes.Load())
		})
	}
}

func TestFetcherUsesProvidedAuthConfig(t *testing.T) {
	var requests atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, key, ok := r.BasicAuth()
		if !ok || id != "caller-id" || key != "caller-key" {
			t.Error("request did not use caller-owned auth config")
		}
		requests.Add(1)
		switch r.Method {
		case http.MethodPost:
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"job"}`))
		case http.MethodGet:
			_, _ = w.Write([]byte(`{"state":"DONE GATHERING RESULTS","recordCount":0}`))
		case http.MethodDelete:
			w.WriteHeader(http.StatusOK)
		default:
			t.Error("unexpected request method")
		}
	}))
	config := filepath.Join(t.TempDir(), "curl-auth.conf")
	require.NoError(t, os.WriteFile(config, []byte("user = \"caller-id:caller-key\"\n"), 0o600))
	stdout, stderr, err := runFetcher(t, server, map[string]string{
		"SUMO_AUTH_CONFIG_FILE": config, "SUMO_ACCESS_ID": "", "SUMO_ACCESS_KEY": "",
	})
	require.NoError(t, err, "%s", stderr)
	require.Empty(t, stdout)
	require.Empty(t, stderr)
	require.EqualValues(t, 3, requests.Load())
	require.FileExists(t, config, "the caller owns cleanup of its auth file")
}

func TestFetcherIgnoresWindowBoundariesFromEnvironment(t *testing.T) {
	server, calls := newSumoJobServer(t, "", "", "", http.StatusOK)

	stdout, stderr, err := runFetcher(t, server, map[string]string{
		"SUMO_WINDOW_START": "2000-01-01T00:00:00Z",
		"SUMO_WINDOW_END":   "2000-01-01T01:00:00Z",
	})
	require.NoError(t, err, "fetcher failed: %s", stderr)
	require.Empty(t, stderr)
	require.Empty(t, stdout)
	var body struct{ From, To string }
	require.NoError(t, json.Unmarshal(<-calls.created, &body))
	require.Equal(t, windowStart, body.From)
	require.Equal(t, windowEnd, body.To)
}

func TestFetcherUsesConfiguredAPIBaseForEntireSearchLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name, base, wantBase string
	}{
		{"default", "", "https://api.sumologic.com/api"},
		{"regional", "https://api.eu.sumologic.com/api", "https://api.eu.sumologic.com/api"},
		{"trailing slashes", "https://api.jp.sumologic.com/api///", "https://api.jp.sumologic.com/api"},
		{"AU", "https://api.au.sumologic.com/api", "https://api.au.sumologic.com/api"},
		{"CA", "https://api.ca.sumologic.com/api", "https://api.ca.sumologic.com/api"},
		{"CH", "https://api.ch.sumologic.com/api", "https://api.ch.sumologic.com/api"},
		{"DE", "https://api.de.sumologic.com/api", "https://api.de.sumologic.com/api"},
		{"ESC", "https://api.esc.sumologic.com/api", "https://api.esc.sumologic.com/api"},
		{"FED", "https://api.fed.sumologic.com/api", "https://api.fed.sumologic.com/api"},
		{"KR", "https://api.kr.sumologic.com/api", "https://api.kr.sumologic.com/api"},
		{"US2", "https://api.us2.sumologic.com/api", "https://api.us2.sumologic.com/api"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, calls := newSumoJobServer(t, "", `{"state":"DONE GATHERING RESULTS","recordCount":1}`,
				`{"fields":[],"records":[{"map":{"cluster_id":"11111111-1111-4111-8111-111111111111","cli_token_issuances":"7"}}]}`, http.StatusOK)
			stdout, stderr, err := runFetcher(t, server, map[string]string{
				"SUMO_API_BASE": tc.base, "TEST_SUMO_EXPECTED_API_BASE": tc.wantBase,
			})
			require.NoError(t, err, "fetcher failed: %s", stderr)
			require.Contains(t, string(stdout), `"count":7`)
			require.Empty(t, stderr)
			require.Len(t, calls.created, 1)
			require.EqualValues(t, 1, calls.polls.Load())
			require.EqualValues(t, 1, calls.records.Load())
			require.EqualValues(t, 1, calls.deletes.Load())
		})
	}
}

func TestFetcherRejectsInvalidAPIBaseBeforeNetworkAccess(t *testing.T) {
	for name, base := range map[string]string{
		"HTTP":               "http://api.eu.sumologic.com/api",
		"credentials":        "https://private-id:private-key@api.eu.sumologic.com/api",
		"query":              "https://api.eu.sumologic.com/api?parameter=value",
		"fragment":           "https://api.eu.sumologic.com/api#fragment",
		"space":              "https://api.eu.sumologic.com/api path",
		"leading whitespace": " https://api.eu.sumologic.com/api",
		"tab":                "https://api.eu.sumologic.com/api\t",
		"newline":            "https://api.eu.sumologic.com/api\n",
		"missing host":       "https:///api",
		"untrusted host":     "https://sumo.example.test/api",
		"lookalike suffix":   "https://api.sumologic.com.example.test/api",
		"lookalike prefix":   "https://evil-api.sumologic.com/api",
		"unknown region":     "https://api.unknown.sumologic.com/api",
		"non-API host":       "https://service.eu.sumologic.com/api",
		"custom port":        "https://api.eu.sumologic.com:8443/api",
		"custom path":        "https://api.eu.sumologic.com/custom/api",
		"path traversal":     "https://api.eu.sumologic.com/api/../other",
		"backslash":          `https://api.eu.sumologic.com\@example.test/api`,
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				http.Error(w, "unexpected request", http.StatusInternalServerError)
			}))
			curlCalls := filepath.Join(t.TempDir(), "curl-calls")
			stdout, stderr, err := runFetcher(t, server, map[string]string{
				"SUMO_API_BASE": base, "TEST_SUMO_CURL_CALLS_FILE": curlCalls,
			})
			require.Error(t, err)
			require.Empty(t, stdout)
			require.Contains(t, string(stderr), "SUMO_API_BASE")
			require.NotContains(t, string(stderr), "private-id")
			require.NotContains(t, string(stderr), "private-key")
			require.NoFileExists(t, curlCalls, "invalid endpoints must fail before invoking curl")
			require.Zero(t, requests.Load())
		})
	}
}

func TestFetcherUsesCurrentFourHourWindow(t *testing.T) {
	before := time.Now().UTC().Truncate(time.Second)
	server, calls := newSumoJobServer(t, "", "", "", http.StatusOK)

	stdout, stderr, err := runFetcher(t, server, map[string]string{
		"TEST_SUMO_NOW_EPOCH": "",
	})
	require.NoError(t, err, "fetcher failed: %s", stderr)
	require.Empty(t, stderr)
	require.Empty(t, stdout)

	var requestBody struct{ From, To string }
	require.NoError(t, json.Unmarshal(<-calls.created, &requestBody))
	end, err := time.Parse(time.RFC3339, requestBody.To)
	require.NoError(t, err)
	start, err := time.Parse(time.RFC3339, requestBody.From)
	require.NoError(t, err)
	after := time.Now().UTC().Truncate(time.Second)
	require.False(t, end.Before(before), "window should end at invocation time")
	require.False(t, end.After(after), "window should not end in the future")
	require.Equal(t, 4*time.Hour, end.Sub(start), "window must cover exactly four hours")
}

func TestFetcherEmitsNonEmptyAggregateWithFixedWindow(t *testing.T) {
	server, calls := newSumoJobServer(t, "", `{"state":"DONE GATHERING RESULTS","recordCount":1}`,
		`{"fields":[],"records":[{"map":{"cluster_id":"11111111-1111-4111-8111-111111111111","cli_token_issuances":"7"}}]}`, http.StatusOK)

	stdout, stderr, err := runFetcher(t, server, nil)
	require.NoError(t, err, "fetcher failed: %s", stderr)
	require.Empty(t, stderr)
	want := `{"cluster_id":"11111111-1111-4111-8111-111111111111","window_start":"` + windowStart +
		`","window_end":"` + windowEnd + `","count":7}` + "\n"
	require.Equal(t, want, string(stdout))
	require.EqualValues(t, 1, calls.deletes.Load())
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
	for _, trace := range []string{"false", "true"} {
		var requests atomic.Int32
		server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if r.Method != http.MethodPost || r.URL.Path != "/api/v2/search/jobs" {
				t.Error("unexpected request")
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"PRIVATE_API_BODY"}`))
		}))
		stdout, stderr, err := runFetcher(t, server, map[string]string{
			"TEST_SUMO_TRACE": trace, "SUMO_ACCESS_ID": "PRIVATE_ACCESS_ID", "SUMO_ACCESS_KEY": "PRIVATE_ACCESS_KEY",
		})
		require.Error(t, err)
		require.Empty(t, stdout)
		require.Contains(t, string(stderr), "HTTP 401 authentication error")
		for _, private := range []string{"PRIVATE_ACCESS_ID", "PRIVATE_ACCESS_KEY", "PRIVATE_API_BODY"} {
			require.NotContains(t, string(stdout), private)
			require.NotContains(t, string(stderr), private)
		}
		require.EqualValues(t, 1, requests.Load())
	}
}

func runFetcher(t *testing.T, server *httptest.Server, extra map[string]string, args ...string) ([]byte, []byte, error) {
	t.Helper()
	return runSumoCommand(t, server, extra, "../scripts/fetch-sumo-cli-login-counts.sh", args...)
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
		{"SUMO_AUTH_CONFIG_FILE": "/nonexistent/sumo-auth.conf"},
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
