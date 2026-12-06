package commands

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// TestCardsExecute_EchoesAuthoritativeDatabase pins W3's "cards execute
// echoes the card's authoritative database_id the same way" requirement:
// after executing, the response's own database_id (not any cached alias
// metadata) drives a "database: N (Name)" stderr echo — the visibility fix
// for "which DB did this actually run against" confusion.
func TestCardsExecute_EchoesAuthoritativeDatabase(t *testing.T) {
	resetDBListCacheForTest()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/card/53/query":
			_, _ = w.Write([]byte(`{"database_id":2,"row_count":1,"running_time":10,"data":{"cols":[{"name":"n"}],"rows":[[1]]}}`))
		case r.URL.Path == "/api/database":
			_, _ = w.Write([]byte(`{"data":[{"id":2,"name":"Example Replica","engine":"mysql"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	origStdout, origStderr := os.Stdout, os.Stderr
	rOut, wOut, _ := os.Pipe()
	rErr, wErr, _ := os.Pipe()
	os.Stdout, os.Stderr = wOut, wErr

	runErr := cardsExecuteCmd.RunE(cardsExecuteCmd, []string{"53"})

	wOut.Close()
	wErr.Close()
	os.Stdout, os.Stderr = origStdout, origStderr
	_, _ = io.ReadAll(rOut)
	stderrBytes, _ := io.ReadAll(rErr)

	if runErr != nil {
		t.Fatalf("RunE: %v", runErr)
	}
	if !strings.Contains(string(stderrBytes), "database: 2 (Example Replica)") {
		t.Errorf("expected the resolved-DB echo on stderr, got: %q", stderrBytes)
	}
}

// TestCardsExecute_UnreachableDBHint pins W8's failure-path hint: when a
// card's query fails AND a follow-up probe of the card's own database also
// fails, the error must name the dead database so the failure reads as
// "the DB is down" rather than "the SQL/card is broken".
func TestCardsExecute_UnreachableDBHint(t *testing.T) {
	resetDBListCacheForTest()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/card/53/query":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"query failed"}`))
		case r.URL.Path == "/api/card/53":
			_, _ = w.Write([]byte(`{"id":53,"database_id":35,"name":"funnel"}`))
		case r.URL.Path == "/api/dataset":
			// The follow-up health probe against database_id=35 — also dead.
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"database unreachable"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	runErr := cardsExecuteCmd.RunE(cardsExecuteCmd, []string{"53"})

	if runErr == nil {
		t.Fatal("expected an error when the card query fails")
	}
	if !strings.Contains(runErr.Error(), "card's database_id=35 unreachable") {
		t.Errorf("expected the unreachable-DB hint in the error, got: %v", runErr)
	}
	if !strings.Contains(runErr.Error(), "ordini-kpi") {
		t.Errorf("expected the hint to point at ordini-kpi, got: %v", runErr)
	}
}

// TestCardsExecute_NoHintWhenDBIsHealthy pins the negative case: a card
// query failure whose database probes healthy must NOT get the
// unreachable-DB hint appended — that would misdirect a genuine SQL/card
// bug as a database outage.
func TestCardsExecute_NoHintWhenDBIsHealthy(t *testing.T) {
	resetDBListCacheForTest()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/card/53/query":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"Unknown column 'x'"}`))
		case r.URL.Path == "/api/card/53":
			_, _ = w.Write([]byte(`{"id":53,"database_id":2,"name":"orders-by-product"}`))
		case r.URL.Path == "/api/dataset":
			// The follow-up health probe succeeds — DB is fine, it's the SQL.
			_, _ = w.Write([]byte(`{"row_count":1,"running_time":1,"database_id":2,"data":{"cols":[{"name":"1"}],"rows":[[1]]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	runErr := cardsExecuteCmd.RunE(cardsExecuteCmd, []string{"53"})

	if runErr == nil {
		t.Fatal("expected an error when the card query fails")
	}
	if strings.Contains(runErr.Error(), "unreachable") {
		t.Errorf("must not append the unreachable-DB hint when the DB probes healthy, got: %v", runErr)
	}
}

// resetCardsExportFlags restores cardsExportFormat/cardsExportParams after a
// test mutates them via cardsExportCmd's flag vars directly.
func resetCardsExportFlags(t *testing.T) {
	t.Helper()
	origFormat, origParams := cardsExportFormat, cardsExportParams
	t.Cleanup(func() { cardsExportFormat, cardsExportParams = origFormat, origParams })
}

// TestCardsExport_CSV_200WithJSONErrorBodyIsAQueryError pins the same
// real-world bug query --csv had (found via live smoke testing): Metabase's
// /api/card/:id/query/csv endpoint responds 200 OK with a JSON error body —
// not real CSV — when the underlying query fails. Before the shared
// streamExport helper, cards export bare-io.Copy'd the response, so this
// JSON silently streamed to stdout as if it were CSV data, exit 0.
func TestCardsExport_CSV_200WithJSONErrorBodyIsAQueryError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"error":"Unknown column 'bad_col' in 'field list'","error_type":"invalid-query"}`))
	}))
	defer srv.Close()

	stdout, stderr, err := runMbx(t, "cards", "export", "53", "--format", "csv", "--url", srv.URL, "--api-key", "k")
	if err == nil {
		t.Fatal("expected an error for a 200-with-JSON-error-body export response")
	}
	if stdout != "" {
		t.Errorf("the JSON error body must NOT be streamed to stdout as if it were CSV, got: %q", stdout)
	}
	var qe *queryError
	if !errors.As(err, &qe) {
		t.Fatalf("expected a *queryError, got %T: %v", err, err)
	}
	if qe.Kind != "unknown_column" || qe.Column != "bad_col" {
		t.Errorf("unexpected queryError: %+v", qe)
	}
	lines := envelopeLines(stderr)
	if len(lines) != 1 || gjson.Get(lines[0], "error.kind").String() != "unknown_column" {
		t.Errorf("expected exactly one unknown_column envelope, got: %q", lines)
	}
}

// TestCardsExport_JSON_LegitCurlyBodyStreamsThroughUnchanged pins the
// negative case the review flagged: for --format json, a response body that
// starts with '{' can be LEGITIMATE export data, not an error. It must
// stream through byte-identical (no envelope, exit 0) as long as it has no
// "error" key — distinguishing this from the error case above must be based
// on the JSON shape, not just the leading byte.
func TestCardsExport_JSON_LegitCurlyBodyStreamsThroughUnchanged(t *testing.T) {
	resetCardsExportFlags(t)
	const legitBody = `{"count": 1, "columns": ["id"], "rows": [[1]]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(legitBody))
	}))
	defer srv.Close()

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()
	cardsExportFormat = "json"

	origStdout := os.Stdout
	rOut, wOut, _ := os.Pipe()
	os.Stdout = wOut

	runErr := cardsExportCmd.RunE(cardsExportCmd, []string{"53"})

	wOut.Close()
	os.Stdout = origStdout
	stdoutBytes, _ := io.ReadAll(rOut)

	if runErr != nil {
		t.Fatalf("RunE: %v", runErr)
	}
	if string(stdoutBytes) != legitBody {
		t.Errorf("legit '{'-leading body must stream through byte-identical, got: %q, want: %q", stdoutBytes, legitBody)
	}
}

// TestCardsExecute_UnreachableDBHint_FailedBody pins the hint on the failure
// shape a dead database actually has: HTTP 202 with status "failed" in the
// body (the hint used to be added only for an HTTP-level error). The hint
// shows in the human error and in the envelope.
func TestCardsExecute_UnreachableDBHint_FailedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/card/53/query", "/api/dataset":
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(deadDBBody))
		case "/api/card/53":
			_, _ = w.Write([]byte(`{"id":53,"database_id":35,"name":"funnel"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	stdout, stderr, err := runMbx(t, "cards", "execute", "53", "--url", srv.URL, "--api-key", "k")
	if err == nil {
		t.Fatalf("expected an error, got stdout: %q", stdout)
	}
	if !strings.HasPrefix(err.Error(), "query error: Failed to create connection") ||
		!strings.Contains(err.Error(), "card's database_id=35 unreachable") {
		t.Errorf("expected the query error with the unreachable-DB hint, got: %v", err)
	}
	var qe *queryError
	if !errors.As(err, &qe) {
		t.Fatalf("expected a *queryError in the chain, got %T", err)
	}
	lines := envelopeLines(stderr)
	if len(lines) != 1 {
		t.Fatalf("expected exactly one envelope line, got %d: %q", len(lines), stderr)
	}
	if gjson.Get(lines[0], "error.kind").String() != "query_error" ||
		!strings.Contains(gjson.Get(lines[0], "error.hint").String(), "database_id=35 unreachable") {
		t.Errorf("unexpected envelope: %s", lines[0])
	}
}

// TestCardsExecute_NoHintWhenDBIsHealthy_FailedBody is the negative case for
// the 202-body path: the card's query failed but its database answers.
func TestCardsExecute_NoHintWhenDBIsHealthy_FailedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/card/53/query":
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(failedBody))
		case "/api/card/53":
			_, _ = w.Write([]byte(`{"id":53,"database_id":2}`))
		case "/api/dataset":
			_, _ = w.Write([]byte(datasetBody(1)))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	_, _, err := runMbx(t, "cards", "execute", "53", "--url", srv.URL, "--api-key", "k")
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "unreachable") {
		t.Errorf("must not add the unreachable-DB hint when the DB probes healthy, got: %v", err)
	}
}

// TestCardsExecute_RowCap pins `cards execute --rows`: the agent default of
// 100 (it used to dump the whole result, up to 2,000 rows, in agent mode),
// --rows 0 to lift it, an explicit --rows N, and no cap outside agent mode.
// The cap is applied client-side, so nothing about it is sent to Metabase.
func TestCardsExecute_RowCap(t *testing.T) {
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/card/53/query":
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(datasetBody(150)))
		case "/api/database":
			_, _ = w.Write([]byte(`{"data":[{"id":2,"name":"Example Replica","engine":"mysql"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	base := []string{"cards", "execute", "53", "--url", srv.URL, "--api-key", "k"}

	cases := []struct {
		name     string
		agent    bool
		extra    []string
		wantRows int
		wantCap  int // 0 = no truncation marker
	}{
		{"agent default", true, nil, 100, 100},
		{"agent --rows 0", true, []string{"--rows", "0"}, 150, 0},
		{"agent --rows 10", true, []string{"--rows", "10"}, 10, 10},
		{"agent --rows 150 (exact fit)", true, []string{"--rows", "150"}, 150, 0},
		{"human default", false, nil, 150, 0},
		{"human --rows 149", false, []string{"--rows", "149"}, 149, 149},
	}
	for _, tc := range cases {
		setAgentMode(t, tc.agent)
		stdout, _, err := runMbx(t, append(append([]string{}, base...), tc.extra...)...)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if n := len(gjson.Get(stdout, "rows").Array()); n != tc.wantRows {
			t.Errorf("%s: returned %d rows, want %d", tc.name, n, tc.wantRows)
		}
		if n := gjson.Get(stdout, "row_count").Int(); n != int64(tc.wantRows) {
			t.Errorf("%s: row_count = %d, want %d", tc.name, n, tc.wantRows)
		}
		if tc.wantCap == 0 {
			if gjson.Get(stdout, "truncated").Exists() {
				t.Errorf("%s: must not be marked truncated", tc.name)
			}
		} else if !gjson.Get(stdout, "truncated").Bool() || gjson.Get(stdout, "row_cap").Int() != int64(tc.wantCap) ||
			gjson.Get(stdout, "row_cap_source").String() != "client" {
			t.Errorf("%s: expected truncated/row_cap=%d/client", tc.name, tc.wantCap)
		}
		if gjson.GetBytes(gotBody, "constraints").Exists() {
			t.Errorf("%s: the cap must not be sent to the card-query endpoint: %s", tc.name, gotBody)
		}
	}
}
