package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSumoAggregateEmitsSortedAggregateRecordsAndDeletesJob(t *testing.T) {
	var mu sync.Mutex
	var requestPaths []string
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requestPaths = append(requestPaths, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		user, password, ok := r.BasicAuth()
		if !ok || user != "github-access-id" || password != "github-access-key" {
			t.Errorf("unexpected basic authentication credentials")
		}

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/search/jobs":
			var body struct {
				Query               string `json:"query"`
				From                string `json:"from"`
				To                  string `json:"to"`
				Timezone            string `json:"timezone"`
				IntervalTimeType    string `json:"intervalTimeType"`
				RequiresRawMessages string `json:"requiresRawMessages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode search request: %v", err)
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			query, err := os.ReadFile("../scripts/sumo-cli-login-counts.query")
			if err != nil {
				t.Errorf("read query asset: %v", err)
			}
			if got := queryWithoutComments(string(query)); got != baselineQuery {
				t.Errorf("query asset differs from the validated predicate")
			}
			if queryWithoutComments(body.Query) != baselineQuery || body.From != windowStart || body.To != windowEnd || body.Timezone != "UTC" || body.IntervalTimeType != "messageTime" || body.RequiresRawMessages != "false" {
				t.Errorf("unexpected search request fields: from=%q to=%q timezone=%q interval=%q requiresRawMessages=%q",
					body.From, body.To, body.Timezone, body.IntervalTimeType, body.RequiresRawMessages)
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"job-123"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-123":
			_, _ = w.Write([]byte(`{"state":"DONE GATHERING RESULTS","messageCount":999,"recordCount":3,"pendingWarnings":[],"pendingErrors":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-123/records":
			if got := r.URL.Query().Get("limit"); got != "2" {
				t.Errorf("unexpected records limit %q", got)
			}
			switch r.URL.Query().Get("offset") {
			case "0":
				_, _ = w.Write([]byte(`{"fields":[],"records":[{"map":{"cluster_id":"uuid-b","cli_token_issuances":"2"}},{"map":{"cluster_id":"uuid-a","cli_token_issuances":"12"}}]}`))
			case "2":
				_, _ = w.Write([]byte(`{"fields":[],"records":[{"map":{"cluster_id":"uuid-c","cli_token_issuances":"0"}}]}`))
			default:
				t.Errorf("unexpected record offset %q", r.URL.Query().Get("offset"))
				http.Error(w, "unexpected offset", http.StatusBadRequest)
			}
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v2/search/jobs/job-123":
			_, _ = w.Write([]byte(`{"jobId":"job-123"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	stdout, stderr, err := runSumoAggregate(t, server, map[string]string{
		"SUMO_RECORDS_PAGE_SIZE": "2", "SUMO_ACCESS_ID": "github-access-id", "SUMO_ACCESS_KEY": "github-access-key",
	})
	require.NoError(t, err, "fetcher failed: %s", string(stderr))
	require.Empty(t, string(stderr))
	require.Equal(t, strings.Join([]string{
		`{"cluster_id":"uuid-a","window_start":"2026-11-25T10:06:05Z","window_end":"2026-11-25T14:06:05Z","count":12}`,
		`{"cluster_id":"uuid-b","window_start":"2026-11-25T10:06:05Z","window_end":"2026-11-25T14:06:05Z","count":2}`,
		`{"cluster_id":"uuid-c","window_start":"2026-11-25T10:06:05Z","window_end":"2026-11-25T14:06:05Z","count":0}`,
	}, "\n")+"\n", string(stdout))

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{
		"POST /api/v2/search/jobs",
		"GET /api/v2/search/jobs/job-123",
		"GET /api/v2/search/jobs/job-123/records?offset=0&limit=2",
		"GET /api/v2/search/jobs/job-123/records?offset=2&limit=2",
		"DELETE /api/v2/search/jobs/job-123",
	}, requestPaths)
}

func TestSumoAggregateRejectsWarningOnAggregateRecordsPageAndDeletesJob(t *testing.T) {
	for _, test := range []struct {
		name    string
		warning string
		want    string
	}{
		{name: "nonempty warning", warning: `"PAGE_WARNING_SENTINEL"`, want: "reported a warning"},
		{name: "malformed warning type", warning: `false`, want: "invalid response"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var deleteCalls atomic.Int32
			server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost:
					w.WriteHeader(http.StatusAccepted)
					_, _ = w.Write([]byte(`{"id":"job-record-warning"}`))
				case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-record-warning":
					_, _ = w.Write([]byte(`{"state":"DONE GATHERING RESULTS","recordCount":1,"pendingWarnings":[],"pendingErrors":[]}`))
				case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-record-warning/records":
					_, _ = fmt.Fprintf(w, `{"warning":%s,"records":[{"map":{"cluster_id":"uuid-a","cli_token_issuances":"1"}}]}`, test.warning)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v2/search/jobs/job-record-warning":
					deleteCalls.Add(1)
					_, _ = w.Write([]byte(`{"jobId":"job-record-warning"}`))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))

			stdout, stderr, err := runSumoAggregate(t, server, nil)
			require.Error(t, err)
			require.Empty(t, stdout)
			require.Contains(t, string(stderr), test.want)
			require.NotContains(t, string(stderr), "PAGE_WARNING_SENTINEL")
			require.EqualValues(t, 1, deleteCalls.Load())
		})
	}
}

func TestSumoAggregateRejectsMalformedAggregateCountsAndDeletesJob(t *testing.T) {
	for _, test := range []struct {
		name string
		row  string
	}{
		{name: "negative", row: `{"cluster_id":"uuid-a","cli_token_issuances":"-1"}`},
		{name: "fractional", row: `{"cluster_id":"uuid-a","cli_token_issuances":"1.5"}`},
		{name: "missing count", row: `{"cluster_id":"uuid-a"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var deleteCalls atomic.Int32
			server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost:
					w.WriteHeader(http.StatusAccepted)
					_, _ = w.Write([]byte(`{"id":"job-malformed"}`))
				case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-malformed":
					_, _ = w.Write([]byte(`{"state":"DONE GATHERING RESULTS","recordCount":1,"pendingWarnings":[],"pendingErrors":[]}`))
				case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-malformed/records":
					_, _ = fmt.Fprintf(w, `{"fields":[],"records":[{"map":%s}]}`, test.row)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v2/search/jobs/job-malformed":
					deleteCalls.Add(1)
					_, _ = w.Write([]byte(`{"jobId":"job-malformed"}`))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))

			stdout, stderr, err := runSumoAggregate(t, server, nil)
			require.Error(t, err)
			require.Empty(t, stdout)
			require.Contains(t, string(stderr), "malformed count")
			require.EqualValues(t, 1, deleteCalls.Load())
		})
	}
}

func TestSumoAggregateDoesNotLogOrPersistUnvalidatedData(t *testing.T) {
	const private = "PRIVATE_AUDIT_DATA"
	for _, test := range []struct {
		name       string
		statusBody string
		recordBody string
		wantError  bool
	}{
		{
			name:       "unexpected state is not a log message",
			statusBody: `{"state":"PRIVATE_AUDIT_DATA"}`,
			wantError:  true,
		},
		{
			name:       "reject raw audit fields mixed with aggregates",
			statusBody: `{"state":"DONE GATHERING RESULTS","recordCount":1}`,
			recordBody: `{"records":[{"map":{"cluster_id":"uuid-a","cli_token_issuances":"1","_raw":"PRIVATE_AUDIT_DATA"}}]}`,
			wantError:  true,
		},
		{
			name:       "discard response metadata before persistence",
			statusBody: `{"state":"DONE GATHERING RESULTS","recordCount":1}`,
			recordBody: `{"diagnostic":"PRIVATE_AUDIT_DATA","records":[{"map":{"cluster_id":"uuid-a","cli_token_issuances":"1"}}]}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			var deleteCalls atomic.Int32
			server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v2/search/jobs":
					w.WriteHeader(http.StatusAccepted)
					_, _ = w.Write([]byte(`{"id":"job-private"}`))
				case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-private":
					_, _ = w.Write([]byte(test.statusBody))
				case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-private/records":
					_, _ = w.Write([]byte(test.recordBody))
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v2/search/jobs/job-private":
					deleteCalls.Add(1)
					// Inspect while the script is still running, before its EXIT
					// cleanup can hide a response that was written to disk.
					err := filepath.WalkDir(tmpDir, func(path string, entry fs.DirEntry, err error) error {
						if err != nil || entry.IsDir() {
							return err
						}
						contents, err := os.ReadFile(path)
						if err != nil {
							return err
						}
						if bytes.Contains(contents, []byte(private)) {
							t.Errorf("unvalidated response data persisted in %s", filepath.Base(path))
						}
						return nil
					})
					if err != nil {
						t.Errorf("inspect temporary files: %v", err)
					}
					_, _ = w.Write([]byte(`{"jobId":"job-private"}`))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))

			stdout, stderr, err := runSumoAggregate(t, server, map[string]string{"TMPDIR": tmpDir})
			if test.wantError {
				require.Error(t, err)
				require.Empty(t, stdout)
			} else {
				require.NoError(t, err, "fetcher failed: %s", stderr)
				require.JSONEq(t, `{"cluster_id":"uuid-a","window_start":"2026-11-25T10:06:05Z","window_end":"2026-11-25T14:06:05Z","count":1}`, string(stdout))
			}
			require.NotContains(t, string(stdout), private)
			require.NotContains(t, string(stderr), private)
			require.EqualValues(t, 1, deleteCalls.Load())
			files, err := os.ReadDir(tmpDir)
			require.NoError(t, err)
			require.Empty(t, files, "temporary credentials and aggregates must be removed")
		})
	}
}

func runSumoAggregate(t *testing.T, server *httptest.Server, extra map[string]string) ([]byte, []byte, error) {
	t.Helper()
	return runSumoLayer(t, server, extra, searchSetup+`
source ../scripts/lib/sumo-records.sh
MAX_RECORD_PAGES=${TEST_SUMO_MAX_RECORD_PAGES:-100000}
SUMO_RECORDS_PAGE_SIZE=${SUMO_RECORDS_PAGE_SIZE:-10000}
AGGREGATE_RECORDS_FILE="$TMP_DIR/records.ndjson"
SORTED_RECORDS_FILE="$TMP_DIR/records.sorted"
OUTPUT_FILE="$TMP_DIR/output.ndjson"
: > "$AGGREGATE_RECORDS_FILE"
: > "$OUTPUT_FILE"
START_JSON=$(jq -cn --arg value "$START" '$value')
END_JSON=$(jq -cn --arg value "$END" '$value')
SEARCH_DEADLINE_MS=0
if [[ "${TEST_SUMO_FAIL_OUTPUT_WRITE:-}" == true ]]; then
  printf() {
    if [[ "${1:-}" == '{"cluster_id":'* && ! -e "$TMP_DIR/output-write-failed" ]]; then
      : > "$TMP_DIR/output-write-failed"
      return 1
    fi
    builtin printf "$@"
  }
fi
fetch_with_cleanup
`)
}

func TestSumoAggregateDeletesJobWhenAcceptedIdentifierIsInvalid(t *testing.T) {
	var deleteCalls atomic.Int32
	var pollCalls atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"../unsafe"}`))
		case http.MethodGet:
			pollCalls.Add(1)
			t.Errorf("invalid job identifiers must never be polled")
		case http.MethodDelete:
			if r.URL.EscapedPath() != "/api/v2/search/jobs/..%2Funsafe" {
				t.Errorf("cleanup identifier was not encoded as one path segment: %s", r.URL.EscapedPath())
			}
			deleteCalls.Add(1)
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			http.NotFound(w, r)
		}
	}))

	stdout, stderr, err := runSumoAggregate(t, server, nil)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "invalid identifier")
	require.Zero(t, pollCalls.Load())
	require.EqualValues(t, 1, deleteCalls.Load())
}

func TestSumoAggregateUsesMillisecondDeadlineForHTTPRequests(t *testing.T) {
	var polls atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			time.Sleep(1300 * time.Millisecond)
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"job-deadline"}`))
		case http.MethodGet:
			polls.Add(1)
			_, _ = w.Write([]byte(`{"state":"DONE GATHERING RESULTS","recordCount":0}`))
		case http.MethodDelete:
			_, _ = w.Write([]byte(`{"jobId":"job-deadline"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			http.NotFound(w, r)
		}
	}))

	stdout, stderr, err := runSumoAggregate(t, server, map[string]string{"SUMO_SEARCH_TIMEOUT_SECONDS": "1"})
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "SUMO_SEARCH_TIMEOUT_SECONDS")
	require.Zero(t, polls.Load(), "the expired create request must not continue to polling")
}

func TestSumoAggregateWithholdsIncompleteOrUncleanedResults(t *testing.T) {
	for _, test := range []struct {
		name         string
		count        int
		records      string
		deleteStatus int
		wantError    string
	}{
		{"missing page", 1, `[]`, http.StatusOK, "ended before"},
		{"empty result cleanup failed", 0, `[]`, http.StatusInternalServerError, "cleanup failed"},
		{"oversized page", 1, `[{"map":{"cluster_id":"a","cli_token_issuances":"1"}},{"map":{"cluster_id":"b","cli_token_issuances":"2"}}]`, http.StatusOK, "exceeded the completed job"},
		{"duplicate cluster", 2, `[{"map":{"cluster_id":"a","cli_token_issuances":"1"}},{"map":{"cluster_id":"a","cli_token_issuances":"2"}}]`, http.StatusOK, "duplicate cluster"},
		{"deletion failed", 1, `[{"map":{"cluster_id":"a","cli_token_issuances":"1"}}]`, http.StatusInternalServerError, "cleanup failed"},
		{"large integer", 1, `[{"map":{"cluster_id":"a","cli_token_issuances":"9007199254740993"}}]`, http.StatusOK, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			var deletes atomic.Int32
			server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost:
					w.WriteHeader(http.StatusAccepted)
					_, _ = w.Write([]byte(`{"id":"job-bounds"}`))
				case r.Method == http.MethodDelete:
					deletes.Add(1)
					w.WriteHeader(test.deleteStatus)
				case strings.HasSuffix(r.URL.Path, "/records"):
					_, _ = fmt.Fprintf(w, `{"records":%s}`, test.records)
				default:
					_, _ = fmt.Fprintf(w, `{"state":"DONE GATHERING RESULTS","recordCount":%d}`, test.count)
				}
			}))
			stdout, stderr, err := runSumoAggregate(t, server, nil)
			if test.wantError != "" {
				require.Error(t, err)
				require.Empty(t, stdout)
				require.Contains(t, string(stderr), test.wantError)
			} else {
				require.NoError(t, err, "%s", stderr)
				require.Contains(t, string(stdout), `"count":9007199254740993`)
			}
			require.Positive(t, deletes.Load())
		})
	}
}

func TestSumoAggregateStopsWhenRecordPageLimitIsReached(t *testing.T) {
	server, recordCalls, deleteCalls := newAggregateRecordsTestServer(t, 2,
		`[{"map":{"cluster_id":"uuid-a","cli_token_issuances":"1"}}]`)
	stdout, stderr, err := runSumoAggregate(t, server, map[string]string{
		"SUMO_RECORDS_PAGE_SIZE": "1", "TEST_SUMO_MAX_RECORD_PAGES": "1",
	})
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "maximum page count")
	require.EqualValues(t, 1, recordCalls.Load(), "do not request pages beyond the configured maximum")
	require.EqualValues(t, 1, deleteCalls.Load())
}

func TestSumoAggregateStopsWhenRecordsRequestFails(t *testing.T) {
	server, recordCalls, deleteCalls := newAggregateRecordsTestServer(t, 1,
		`[{"map":{"cluster_id":"uuid-a","cli_token_issuances":"1"}}]`)
	stdout, _, err := runSumoAggregate(t, server, map[string]string{
		"TEST_SUMO_CURL_EXIT_ALWAYS": "7", "TEST_SUMO_CURL_FAIL_URL": "/records",
	})
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Zero(t, recordCalls.Load(), "failed curl attempts must not reach the API")
	require.EqualValues(t, 1, deleteCalls.Load(), "the search job must still be deleted")
}

func TestSumoAggregateRejectsFailedOrIncompletePageExtraction(t *testing.T) {
	for _, test := range []struct {
		name      string
		jqFailure string
		wantError string
	}{
		{"failed extraction", "extract-page", "could not extract aggregate records page"},
		{"failed after one record", "partial-page", "could not extract aggregate records page"},
		{"empty extraction", "empty-page", "did not match the validated page count"},
		{"short extraction", "short-page", "did not match the validated page count"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, _, deleteCalls := newAggregateRecordsTestServer(t, 2,
				`[{"map":{"cluster_id":"uuid-a","cli_token_issuances":"1"}},{"map":{"cluster_id":"uuid-b","cli_token_issuances":"2"}}]`)
			stdout, stderr, err := runSumoAggregate(t, server, map[string]string{
				"TEST_SUMO_JQ_FAILURE": test.jqFailure,
			})
			require.Error(t, err)
			require.Empty(t, stdout)
			require.Contains(t, string(stderr), test.wantError)
			require.EqualValues(t, 1, deleteCalls.Load())
		})
	}
}

func TestSumoAggregatePreservesTrailingNewlinesInClusterIdentifiers(t *testing.T) {
	server, _, deleteCalls := newAggregateRecordsTestServer(t, 2,
		`[{"map":{"cluster_id":"uuid-a","cli_token_issuances":"1"}},{"map":{"cluster_id":"uuid-a\n","cli_token_issuances":"2"}}]`)
	stdout, stderr, err := runSumoAggregate(t, server, nil)
	require.NoError(t, err, "%s", stderr)
	require.Empty(t, stderr)
	lines := bytes.Split(bytes.TrimSpace(stdout), []byte("\n"))
	require.Len(t, lines, 2)
	for i, want := range []string{"uuid-a", "uuid-a\n"} {
		var record struct {
			ClusterID string      `json:"cluster_id"`
			Count     json.Number `json:"count"`
		}
		require.NoError(t, json.Unmarshal(lines[i], &record))
		require.Equal(t, want, record.ClusterID)
		require.Equal(t, fmt.Sprint(i+1), record.Count.String())
	}
	require.EqualValues(t, 1, deleteCalls.Load())
}

func TestSumoAggregateWithholdsOutputWhenFirstRowWriteFails(t *testing.T) {
	server, _, deleteCalls := newAggregateRecordsTestServer(t, 2,
		`[{"map":{"cluster_id":"uuid-a","cli_token_issuances":"1"}},{"map":{"cluster_id":"uuid-b","cli_token_issuances":"2"}}]`)
	stdout, stderr, err := runSumoAggregate(t, server, map[string]string{
		"TEST_SUMO_FAIL_OUTPUT_WRITE": "true",
	})
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, string(stderr), "could not write normalized aggregate output")
	require.EqualValues(t, 1, deleteCalls.Load())
}

func TestSumoAggregateWithholdsOutputWhenProcessingFails(t *testing.T) {
	for _, test := range []struct {
		name      string
		jqFailure string
		wantError string
	}{
		{"read job identifier", "read-job-id", "could not read the search job identifier"},
		{"read creation warning", "read-create-warning", "search job creation returned an invalid warning field"},
		{"read job state", "read-job-state", "could not read search job state"},
		{"read job warnings", "read-job-warnings", "could not read search job warnings and errors"},
		{"decode aggregate record", "decode-record", "could not decode an aggregate record"},
		{"extract cluster identifier", "extract-cluster", "aggregate record did not contain a cluster identifier"},
		{"extract validated count", "extract-count", "aggregate record did not contain a count"},
		{"serialize aggregate record", "serialize-record", "could not serialize an aggregate record"},
		{"read page warning", "read-warning", "could not read aggregate records page warning"},
		{"read page length", "read-record-count", "could not read aggregate records page length"},
		{"sort records", "sort-records", "could not sort aggregate records"},
		{"decode sorted record", "decode-sorted-record", "could not decode a sorted aggregate record"},
		{"encode cluster identifier", "encode-cluster", "could not encode a cluster identifier"},
		{"read validated count", "read-validated-count", "could not read a validated aggregate count"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, _, deleteCalls := newAggregateRecordsTestServer(t, 1,
				`[{"map":{"cluster_id":"uuid-a","cli_token_issuances":"1"}}]`)
			stdout, stderr, err := runSumoAggregate(t, server, map[string]string{
				"TEST_SUMO_JQ_FAILURE": test.jqFailure,
			})
			require.Error(t, err)
			require.Empty(t, stdout)
			require.Contains(t, string(stderr), test.wantError)
			require.EqualValues(t, 1, deleteCalls.Load(), "the search job must still be deleted")
		})
	}
}

func newAggregateRecordsTestServer(t *testing.T, recordCount int, records string) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var recordCalls atomic.Int32
	var deleteCalls atomic.Int32
	server := newSumoTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/search/jobs":
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"job-processing"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-processing":
			_, _ = fmt.Fprintf(w, `{"state":"DONE GATHERING RESULTS","recordCount":%d,"pendingWarnings":[],"pendingErrors":[]}`, recordCount)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/search/jobs/job-processing/records":
			recordCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"fields":[],"records":%s}`, records)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v2/search/jobs/job-processing":
			deleteCalls.Add(1)
			_, _ = w.Write([]byte(`{"jobId":"job-processing"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			http.NotFound(w, r)
		}
	}))
	return server, &recordCalls, &deleteCalls
}
