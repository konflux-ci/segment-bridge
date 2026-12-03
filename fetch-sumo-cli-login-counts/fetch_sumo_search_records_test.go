package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	windowStart   = "2026-11-25T10:06:05Z"
	windowEnd     = "2026-11-25T14:06:05Z"
	baselineQuery = `_index="rh_rhtap_production_audit" "oauthaccesstokens"
| json "openshift.cluster_id", "auditID" as cluster_id, audit_id
| json "log_source", "requestURI" as source_kind, request_uri
| json "objectRef.apiGroup", "objectRef.resource" as api_group, resource
| json "verb", "stage", "responseStatus.code" as action, audit_stage, status_code
| json "requestObject.clientName" as oauth_client
| json "requestObject.redirectURI" as callback_uri
| json "user.username" as issuer_actor
| where !isBlank(cluster_id) and !isBlank(audit_id)
| where callback_uri matches /^http:\/\/127[.]0[.]0[.]1:[0-9]+\/callback$/
| where source_kind = "openshiftAPI"
    and request_uri = "/apis/oauth.openshift.io/v1/oauthaccesstokens"
    and api_group = "oauth.openshift.io"
    and resource = "oauthaccesstokens"
    and action = "create"
    and audit_stage = "ResponseComplete"
    and status_code = "201"
    and oauth_client = "openshift-cli-client"
    and issuer_actor = "system:serviceaccount:openshift-authentication:oauth-openshift"
| count as event_copies by cluster_id, audit_id
| count as cli_token_issuances by cluster_id`
)

func TestSumoSearchDeletesJobWhenCreationResponseHasMalformedWarning(t *testing.T) {
	var deleteCalls atomic.Int32
	var statusCalls atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/search/jobs":
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"job-malformed-create","warning":false}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-malformed-create":
			statusCalls.Add(1)
			t.Errorf("malformed creation response must not be polled")
			http.Error(w, "unexpected poll", http.StatusInternalServerError)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v2/search/jobs/job-malformed-create":
			deleteCalls.Add(1)
			_, _ = w.Write([]byte(`{"jobId":"job-malformed-create"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))

	stdout, stderr, err := runSumoSearch(t, server, nil)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "invalid warning field")
	require.Zero(t, statusCalls.Load())
	require.EqualValues(t, 1, deleteCalls.Load(), "accepted jobs must be deleted even when their create response is malformed")
}

func TestSumoSearchAccumulatesPendingWarningsAndErrorsAcrossPolls(t *testing.T) {
	var statusCalls atomic.Int32
	var recordCalls atomic.Int32
	var deleteCalls atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/search/jobs":
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"job-warning"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-warning":
			if statusCalls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"state":"GATHERING RESULTS","pendingWarnings":["WARNING_SENTINEL"],"pendingErrors":["ERROR_SENTINEL"]}`))
				return
			}
			_, _ = w.Write([]byte(`{"state":"DONE GATHERING RESULTS","recordCount":1,"pendingWarnings":[],"pendingErrors":[]}`))
		case r.URL.Path == "/api/v2/search/jobs/job-warning/records":
			recordCalls.Add(1)
			http.Error(w, "records must not be fetched", http.StatusInternalServerError)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v2/search/jobs/job-warning":
			deleteCalls.Add(1)
			_, _ = w.Write([]byte(`{"jobId":"job-warning"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))

	stdout, stderr, err := runSumoSearch(t, server, nil)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "reported warnings or errors")
	require.NotContains(t, string(stderr), "WARNING_SENTINEL")
	require.NotContains(t, string(stderr), "ERROR_SENTINEL")
	require.EqualValues(t, 2, statusCalls.Load())
	require.Zero(t, recordCalls.Load(), "a job with warnings or errors must not supply output")
	require.EqualValues(t, 1, deleteCalls.Load(), "a failed job must still be deleted")
}

func TestSumoSearchRejectsMalformedStatusWarningFieldsAndDeletesJob(t *testing.T) {
	for _, test := range []struct {
		name  string
		field string
	}{
		{name: "warning must be a string", field: `"warning":false`},
		{name: "pending warnings must be an array", field: `"pendingWarnings":false`},
		{name: "pending errors must be an array", field: `"pendingErrors":false`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var recordCalls atomic.Int32
			var deleteCalls atomic.Int32
			server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost:
					w.WriteHeader(http.StatusAccepted)
					_, _ = w.Write([]byte(`{"id":"job-malformed-status"}`))
				case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-malformed-status":
					_, _ = fmt.Fprintf(w, `{"state":"DONE GATHERING RESULTS","recordCount":0,%s}`, test.field)
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/records"):
					recordCalls.Add(1)
					t.Errorf("malformed status response must not be used for records")
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v2/search/jobs/job-malformed-status":
					deleteCalls.Add(1)
					_, _ = w.Write([]byte(`{"jobId":"job-malformed-status"}`))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))

			stdout, stderr, err := runSumoSearch(t, server, nil)
			require.Error(t, err)
			require.Empty(t, stdout)
			require.Contains(t, string(stderr), "invalid response")
			require.Zero(t, recordCalls.Load())
			require.EqualValues(t, 1, deleteCalls.Load())
		})
	}
}

func TestSumoSearchTimesOutAndDeletesRunningJob(t *testing.T) {
	var deleteCalls atomic.Int32
	var statusCalls atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"job-timeout"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-timeout":
			statusCalls.Add(1)
			_, _ = w.Write([]byte(`{"state":"GATHERING RESULTS","pendingWarnings":[],"pendingErrors":[]}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v2/search/jobs/job-timeout":
			deleteCalls.Add(1)
			_, _ = w.Write([]byte(`{"jobId":"job-timeout"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))

	// Leave time for creation before exercising the running-job poll timeout.
	stdout, stderr, err := runSumoSearch(t, server, map[string]string{"SUMO_SEARCH_TIMEOUT_SECONDS": "3"})
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "SUMO_SEARCH_TIMEOUT_SECONDS")
	require.Greater(t, statusCalls.Load(), int32(0))
	require.EqualValues(t, 1, deleteCalls.Load())
}

func TestSumoSearchCapsPollingDelayAtDeadline(t *testing.T) {
	var statusCalls atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		statusCalls.Add(1)
		_, _ = w.Write([]byte(`{"state":"GATHERING RESULTS","pendingWarnings":[],"pendingErrors":[]}`))
	}))

	stdout, stderr, err := runSumoLayer(t, server, nil, searchSetup+`
mock_now=1000
sumo_now_millis() { printf '%s' "$mock_now"; }
sleep() {
  printf '%s' "$1" > "$TMP_DIR/poll-sleep"
  mock_now=1200
}
SEARCH_DEADLINE_MS=1200
JOB_ID=job-poll
if poll_job_until_complete; then exit 1; fi
[[ "$(<"$TMP_DIR/poll-sleep")" == 0.200 ]]
`)
	require.NoError(t, err, "%s", stderr)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "SUMO_SEARCH_TIMEOUT_SECONDS")
	require.EqualValues(t, 1, statusCalls.Load())
}

func TestSumoSearchPreservesSearchErrorWhenCleanupAlsoFails(t *testing.T) {
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"job-cleanup-failure"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-cleanup-failure":
			_, _ = w.Write([]byte(`{"state":"DONE GATHERING RESULTS","pendingWarnings":["PRIVATE_WARNING"],"pendingErrors":[]}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v2/search/jobs/job-cleanup-failure":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"CLEANUP_BODY_MUST_NOT_BE_LOGGED"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))

	stdout, stderr, err := runSumoSearch(t, server, nil)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "reported warnings or errors")
	require.Contains(t, string(stderr), "HTTP 500")
	require.NotContains(t, string(stderr), "PRIVATE_WARNING")
	require.NotContains(t, string(stderr), "CLEANUP_BODY_MUST_NOT_BE_LOGGED")
}

func TestSumoSearchCreatesAggregateQueryAndDeletesCompletedJob(t *testing.T) {
	var deleted atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			var body struct {
				Query string `json:"query"`
				From  string `json:"from"`
				To    string `json:"to"`
				Raw   string `json:"requiresRawMessages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if queryWithoutComments(body.Query) != baselineQuery {
				t.Error("unexpected aggregate query")
			}
			if body.From != windowStart || body.To != windowEnd || body.Raw != "false" {
				t.Error("unexpected search boundaries or raw-message setting")
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"job-complete"}`))
		case http.MethodGet:
			_, _ = w.Write([]byte(`{"state":"DONE GATHERING RESULTS","recordCount":3}`))
		case http.MethodDelete:
			deleted.Add(1)
			_, _ = w.Write([]byte(`{"jobId":"job-complete"}`))
		}
	}))
	stdout, stderr, err := runSumoSearch(t, server, nil)
	require.NoError(t, err, "%s", stderr)
	require.Empty(t, stdout)
	require.Empty(t, stderr)
	require.EqualValues(t, 1, deleted.Load())
}
func queryWithoutComments(query string) string {
	var lines []string
	for line := range strings.SplitSeq(query, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "//") {
			lines = append(lines, line)
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func runSumoSearch(t *testing.T, server *httptest.Server, extra map[string]string) ([]byte, []byte, error) {
	t.Helper()
	return runSumoLayer(t, server, extra, searchSetup+`
set +e
create_job && poll_job_until_complete
status=$?
delete_job
cleanup_status=$?
((status == 0)) || exit "$status"
exit "$cleanup_status"
`)
}

const searchSetup = `
source ../scripts/lib/sumo-search.sh
POLL_INTERVAL_SECONDS=25
JOB_ID=""
JOB_RECORD_COUNT=0
WARNING_SEEN=false
REQUEST_FILE="$TMP_DIR/request.json"
QUERY=$(cat ../scripts/sumo-cli-login-counts.query)
START=2026-11-25T10:06:05Z
END=2026-11-25T14:06:05Z
`

func TestSumoSearchRejectsInvalidJobResponsesAndCleansAcceptedJobs(t *testing.T) {
	for _, test := range []struct {
		name       string
		createBody string
		statusBody string
		want       string
		deletes    int32
	}{
		{"missing id", `{}`, "", "invalid response", 0},
		{"unsafe id", `{"id":"../unsafe"}`, "", "invalid identifier", 1},
		{"dot-segment id", `{"id":".."}`, "", "invalid identifier", 1},
		{"newline id", `{"id":"job\n"}`, "", "invalid identifier", 1},
		{"creation warning", `{"id":"job","warning":"PRIVATE_WARNING"}`, `{"state":"DONE GATHERING RESULTS","recordCount":0}`, "reported warnings or errors", 1},
		{"unknown state", `{"id":"job"}`, `{"state":"UNKNOWN"}`, "incomplete or unrecognized state", 1},
		{"negative count", `{"id":"job"}`, `{"state":"DONE GATHERING RESULTS","recordCount":-1}`, "invalid aggregate record count", 1},
		{"fractional count", `{"id":"job"}`, `{"state":"DONE GATHERING RESULTS","recordCount":1.5}`, "invalid aggregate record count", 1},
		{"string count", `{"id":"job"}`, `{"state":"DONE GATHERING RESULTS","recordCount":"1"}`, "invalid aggregate record count", 1},
		{"oversized count", `{"id":"job"}`, `{"state":"DONE GATHERING RESULTS","recordCount":1000000000}`, "supported aggregate page bound", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			var deleted atomic.Int32
			var polled atomic.Int32
			server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPost:
					w.WriteHeader(http.StatusAccepted)
					_, _ = w.Write([]byte(test.createBody))
				case http.MethodGet:
					polled.Add(1)
					_, _ = w.Write([]byte(test.statusBody))
				case http.MethodDelete:
					wantPath := map[string]string{
						"unsafe id":      "/api/v2/search/jobs/..%2Funsafe",
						"dot-segment id": "/api/v2/search/jobs/%2E%2E",
						"newline id":     "/api/v2/search/jobs/job%0A",
					}[test.name]
					if wantPath != "" && r.URL.EscapedPath() != wantPath {
						t.Errorf("unsafe job identifier was not encoded as one path segment: %s", r.URL.EscapedPath())
					}
					deleted.Add(1)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			stdout, stderr, err := runSumoSearch(t, server, nil)
			require.Error(t, err)
			require.Empty(t, stdout)
			require.Contains(t, string(stderr), test.want)
			require.NotContains(t, string(stderr), "PRIVATE_WARNING")
			require.Equal(t, test.deletes, deleted.Load())
			if test.name == "unsafe id" || test.name == "dot-segment id" || test.name == "newline id" {
				require.Zero(t, polled.Load(), "invalid job IDs must never be polled")
			}
		})
	}
}

func TestSumoSearchBoundsCleanupRetriesAfterSearchDeadline(t *testing.T) {
	var deleteCalls atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deleteCalls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))

	stdout, stderr, err := runSumoLayer(t, server, nil, searchSetup+`
mock_now=1000
sumo_now_millis() { printf '%s' "$mock_now"; }
sleep() { mock_now=$((mock_now + 5000)); }
SEARCH_DEADLINE_MS=1000
JOB_ID=job-cleanup
if delete_job; then exit 1; fi
[[ "$SEARCH_DEADLINE_MS" == 1000 ]]
`)
	require.NoError(t, err, "%s", stderr)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "SUMO_SEARCH_TIMEOUT_SECONDS")
	require.EqualValues(t, 1, deleteCalls.Load(), "cleanup should make one request, then stop at its bounded deadline")
}

func TestSumoSearchRejectsInvalidJobIDBeforePolling(t *testing.T) {
	var requests atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))

	stdout, stderr, err := runSumoLayer(t, server, nil, searchSetup+`
JOB_ID=../unsafe
if poll_job_until_complete; then exit 1; fi
`)
	require.NoError(t, err, "%s", stderr)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "invalid identifier")
	require.Zero(t, requests.Load())
}

func TestSumoSearchStopsWhenCreateRequestFails(t *testing.T) {
	var requests atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))

	stdout, stderr, err := runSumoSearch(t, server, map[string]string{"TEST_SUMO_CURL_EXIT_ONCE": "7"})
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "search job creation request failed after 1 attempt")
	require.Zero(t, requests.Load(), "failed job creation must not poll or attempt cleanup")
}

func TestSumoSearchReportsQueryEncodingFailure(t *testing.T) {
	var requests atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))

	stdout, stderr, err := runSumoLayer(t, server, nil, searchSetup+`
jq() {
  if [[ "${1:-}" == -nc ]]; then return 1; fi
  command jq "$@"
}
if create_job; then exit 1; fi
`)
	require.NoError(t, err, "%s", stderr)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "could not encode the search request")
	require.Zero(t, requests.Load())
}
