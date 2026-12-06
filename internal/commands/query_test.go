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

	"github.com/nicolasacchi/mbx/internal/client"
)

func TestSimplifyQueryResponse_Basic(t *testing.T) {
	resp := []byte(`{"row_count":2,"running_time":23,"database_id":2,"data":{"cols":[{"name":"orders"}],"rows":[[1234],[42]]}}`)
	out := simplifyQueryResponse(resp, 0)
	if gjson.GetBytes(out, "row_count").Int() != 2 {
		t.Errorf("row_count wrong: %s", out)
	}
	if gjson.GetBytes(out, "columns.0").String() != "orders" {
		t.Errorf("columns wrong: %s", out)
	}
	if gjson.GetBytes(out, "running_ms").Int() != 23 {
		t.Errorf("running_ms wrong: %s", out)
	}
	if gjson.GetBytes(out, "database_id").Int() != 2 {
		t.Errorf("database_id wrong: %s", out)
	}
	if gjson.GetBytes(out, "rows.0.0").Int() != 1234 {
		t.Errorf("rows passthrough wrong: %s", out)
	}
	if gjson.GetBytes(out, "truncated").Exists() {
		t.Errorf("must not be marked truncated when rowCap=0: %s", out)
	}
}

// TestSimplifyQueryResponse_ExactTruncation pins the client-cap contract:
// the query is sent asking for rowCap+1 rows, so the marker (truncated:true +
// row_cap:N + row_cap_source:"client") fires only when more than rowCap rows
// came back — and then exactly rowCap rows are returned. A result of exactly
// rowCap rows was not cut and must carry no marker.
func TestSimplifyQueryResponse_ExactTruncation(t *testing.T) {
	const rowCap = 100

	out := simplifyQueryResponse([]byte(datasetBody(rowCap)), rowCap)
	if gjson.GetBytes(out, "truncated").Exists() || gjson.GetBytes(out, "row_cap").Exists() {
		t.Errorf("exactly rowCap rows must not be marked truncated: %s", out[:120])
	}
	if n := gjson.GetBytes(out, "row_count").Int(); n != rowCap {
		t.Errorf("row_count = %d, want %d", n, rowCap)
	}

	out = simplifyQueryResponse([]byte(datasetBody(rowCap+1)), rowCap)
	if !gjson.GetBytes(out, "truncated").Bool() {
		t.Errorf("expected truncated=true for rowCap+1 rows")
	}
	if gjson.GetBytes(out, "row_cap").Int() != rowCap {
		t.Errorf("expected row_cap=%d", rowCap)
	}
	if gjson.GetBytes(out, "row_cap_source").String() != "client" {
		t.Errorf("expected row_cap_source=client")
	}
	if n := len(gjson.GetBytes(out, "rows").Array()); n != rowCap {
		t.Errorf("returned %d rows, want %d", n, rowCap)
	}
	if n := gjson.GetBytes(out, "row_count").Int(); n != rowCap {
		t.Errorf("row_count = %d, want %d (the number of rows returned)", n, rowCap)
	}
	// The rows kept are the first rowCap, in order.
	if first, last := gjson.GetBytes(out, "rows.0.0").Int(), gjson.GetBytes(out, "rows.99.0").Int(); first != 0 || last != 99 {
		t.Errorf("expected rows 0..99, got first=%d last=%d", first, last)
	}
}

func TestSimplifyQueryResponse_NoRows(t *testing.T) {
	resp := []byte(`{"row_count":0,"running_time":1,"database_id":2,"data":{"cols":[]}}`)
	out := simplifyQueryResponse(resp, 0)
	if gjson.GetBytes(out, "rows").String() != "[]" {
		t.Errorf("expected empty rows array when data.rows absent: %s", out)
	}
}

// TestSimplifyQueryResponse_ServerCapMarker pins the W1 contract: with no
// client cap requested (rowCap<=0), a result landing at exactly Metabase's
// 2,000-row display cap gets flagged row_cap_source:"server" — a heuristic,
// since a genuine 2,000-row result looks identical.
func TestSimplifyQueryResponse_ServerCapMarker(t *testing.T) {
	out := simplifyQueryResponse([]byte(datasetBody(metabaseServerRowCap)), 0)
	if !gjson.GetBytes(out, "truncated").Bool() {
		t.Errorf("expected truncated=true at exactly 2000 rows with no client cap")
	}
	if gjson.GetBytes(out, "row_cap").Int() != 2000 {
		t.Errorf("expected row_cap=2000")
	}
	if gjson.GetBytes(out, "row_cap_source").String() != "server" {
		t.Errorf("expected row_cap_source=server")
	}
	if n := gjson.GetBytes(out, "row_count").Int(); n != 2000 {
		t.Errorf("row_count = %d, want 2000", n)
	}
}

// TestSimplifyQueryResponse_JustUnderServerCap pins the negative case: 1,999
// rows with no client cap must NOT be flagged (only an exact 2,000 match is
// pessimistically assumed truncated).
func TestSimplifyQueryResponse_JustUnderServerCap(t *testing.T) {
	out := simplifyQueryResponse([]byte(datasetBody(metabaseServerRowCap-1)), 0)
	if gjson.GetBytes(out, "truncated").Exists() {
		t.Errorf("must not be marked truncated at 1999 rows with no client cap")
	}
}

// TestSimplifyQueryResponse_ClientCapNotReached pins the negative case: a
// client cap that was set but not hit must not emit any marker — including
// at 2,000 rows, where the server heuristic does not apply because the
// query's own max-results constraint replaced Metabase's display cap.
func TestSimplifyQueryResponse_ClientCapNotReached(t *testing.T) {
	out := simplifyQueryResponse([]byte(datasetBody(50)), 100)
	if gjson.GetBytes(out, "truncated").Exists() {
		t.Errorf("must not be marked truncated when fewer rows than the cap came back")
	}
	out = simplifyQueryResponse([]byte(datasetBody(metabaseServerRowCap)), 5000)
	if gjson.GetBytes(out, "truncated").Exists() {
		t.Errorf("must not apply the server heuristic when a client cap was sent")
	}
}

// TestQuery_RowCapRequestsOneExtraRow drives `query --rows N` end to end:
// Metabase is asked for N+1 rows; N+1 back means cut (marker, N rows
// returned), exactly N back means complete (no marker).
func TestQuery_RowCapRequestsOneExtraRow(t *testing.T) {
	setAgentMode(t, false)
	available := 0 // rows the fake database holds
	var gotMax, gotBare int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotMax = gjson.GetBytes(body, "constraints.max-results").Int()
		gotBare = gjson.GetBytes(body, "constraints.max-results-bare-rows").Int()
		n := available
		if gotMax > 0 && int64(n) > gotMax {
			n = int(gotMax)
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(datasetBody(n)))
	}))
	defer srv.Close()
	args := []string{"query", "SELECT n FROM t", "--rows", "5", "--database", "2", "--url", srv.URL, "--api-key", "k"}

	available = 5
	stdout, _, err := runMbx(t, args...)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if gotMax != 6 || gotBare != 6 {
		t.Errorf("expected constraints of rows+1 = 6, got max-results=%d max-results-bare-rows=%d", gotMax, gotBare)
	}
	if gjson.Get(stdout, "truncated").Exists() {
		t.Errorf("exactly --rows rows must not be marked truncated: %s", stdout)
	}
	if gjson.Get(stdout, "row_count").Int() != 5 || len(gjson.Get(stdout, "rows").Array()) != 5 {
		t.Errorf("expected 5 rows: %s", stdout)
	}

	available = 6
	stdout, stderr, err := runMbx(t, args...)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if !gjson.Get(stdout, "truncated").Bool() || gjson.Get(stdout, "row_cap").Int() != 5 ||
		gjson.Get(stdout, "row_cap_source").String() != "client" {
		t.Errorf("expected the client truncation marker: %s", stdout)
	}
	if gjson.Get(stdout, "row_count").Int() != 5 || len(gjson.Get(stdout, "rows").Array()) != 5 {
		t.Errorf("expected exactly 5 rows returned: %s", stdout)
	}
	if !strings.Contains(stderr, "result capped at --rows 5") {
		t.Errorf("expected the stderr warning, got: %q", stderr)
	}

	// --raw prints Metabase's response as is, so it asks for exactly N.
	stdout, _, err = runMbx(t, append(args, "--raw")...)
	if err != nil {
		t.Fatalf("query --raw: %v", err)
	}
	if gotMax != 5 {
		t.Errorf("--raw must ask for exactly --rows, got max-results=%d", gotMax)
	}
	if n := len(gjson.Get(stdout, "data.rows").Array()); n != 5 {
		t.Errorf("--raw returned %d rows, want 5", n)
	}
}

// TestQuery_AgentModeDefaultCap pins the agent default: no --rows under
// agent mode caps at 100 (asking for 101), --rows 0 sends no constraint.
func TestQuery_AgentModeDefaultCap(t *testing.T) {
	setAgentMode(t, true)
	var gotConstraints gjson.Result
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotConstraints = gjson.GetBytes(body, "constraints")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(datasetBody(101)))
	}))
	defer srv.Close()

	stdout, _, err := runMbx(t, "query", "SELECT n FROM t", "--database", "2", "--url", srv.URL, "--api-key", "k")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if gotConstraints.Get("max-results").Int() != agentDefaultRows+1 {
		t.Errorf("expected max-results=%d, got constraints: %s", agentDefaultRows+1, gotConstraints.Raw)
	}
	if !gjson.Get(stdout, "truncated").Bool() || len(gjson.Get(stdout, "rows").Array()) != agentDefaultRows {
		t.Errorf("expected %d rows and the marker", agentDefaultRows)
	}

	stdout, _, err = runMbx(t, "query", "SELECT n FROM t", "--rows", "0", "--database", "2", "--url", srv.URL, "--api-key", "k")
	if err != nil {
		t.Fatalf("query --rows 0: %v", err)
	}
	if gotConstraints.Exists() {
		t.Errorf("--rows 0 must send no constraints, got: %s", gotConstraints.Raw)
	}
	if gjson.Get(stdout, "truncated").Exists() || len(gjson.Get(stdout, "rows").Array()) != 101 {
		t.Errorf("--rows 0 must return every row unmarked")
	}
}

// TestQueryCSV_StreamsThroughExportEndpoint pins W11: --csv must POST to the
// real Metabase export endpoint (nested "query" body, format_rows:false) and
// stream the response through unchanged, rather than hand-rolling CSV from
// the capped /api/dataset JSON response.
func TestQueryCSV_StreamsThroughExportEndpoint(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/csv")
		_, _ = w.Write([]byte("id\n1\n2\n3\n"))
	}))
	defer srv.Close()

	origURL, origKey, origDB, origCSV := urlFlag, apiKeyFlag, databaseFlag, queryCSVFlag
	urlFlag, apiKeyFlag, databaseFlag, queryCSVFlag = srv.URL, "test-key", "2", true
	defer func() {
		urlFlag, apiKeyFlag, databaseFlag, queryCSVFlag = origURL, origKey, origDB, origCSV
	}()

	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w

	runErr := queryCmd.RunE(queryCmd, []string{"SELECT id FROM categories"})

	w.Close()
	os.Stdout = origStdout
	out, _ := io.ReadAll(r)

	if runErr != nil {
		t.Fatalf("RunE: %v", runErr)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/api/dataset/csv" {
		t.Errorf("path = %q, want /api/dataset/csv", gotPath)
	}
	if gjson.GetBytes(gotBody, "format_rows").Type != gjson.False {
		t.Errorf("expected format_rows:false in body: %s", gotBody)
	}
	if gjson.GetBytes(gotBody, "query.database").Int() != 2 {
		t.Errorf("expected nested query.database=2: %s", gotBody)
	}
	if gjson.GetBytes(gotBody, "query.type").String() != "native" {
		t.Errorf("expected nested query.type=native: %s", gotBody)
	}
	if gjson.GetBytes(gotBody, "query.native.query").String() != "SELECT id FROM categories" {
		t.Errorf("expected nested query.native.query to carry the SQL: %s", gotBody)
	}
	if string(out) != "id\n1\n2\n3\n" {
		t.Errorf("stdout not streamed through unchanged: %q", out)
	}
}

// TestQueryCSV_CurlyPrefixedRealCSVStreamsThroughUnchanged pins the edge
// case the review flagged: a genuine CSV export can legitimately start with
// '{' — e.g. a column literally named "{x}" (SELECT 1 AS "{x}"). The
// streamExport peek must not mistake this for an error body; since the
// content isn't valid JSON with an "error" key, it must stream through
// byte-identical with no envelope and exit 0.
func TestQueryCSV_CurlyPrefixedRealCSVStreamsThroughUnchanged(t *testing.T) {
	const realCSV = "{x}\n1\n2\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/csv")
		_, _ = w.Write([]byte(realCSV))
	}))
	defer srv.Close()

	origURL, origKey, origDB, origCSV := urlFlag, apiKeyFlag, databaseFlag, queryCSVFlag
	urlFlag, apiKeyFlag, databaseFlag, queryCSVFlag = srv.URL, "test-key", "2", true
	defer func() {
		urlFlag, apiKeyFlag, databaseFlag, queryCSVFlag = origURL, origKey, origDB, origCSV
	}()

	origStdout, origStderr := os.Stdout, os.Stderr
	rOut, wOut, _ := os.Pipe()
	rErr, wErr, _ := os.Pipe()
	os.Stdout, os.Stderr = wOut, wErr

	runErr := queryCmd.RunE(queryCmd, []string{`SELECT 1 AS "{x}"`})

	wOut.Close()
	wErr.Close()
	os.Stdout, os.Stderr = origStdout, origStderr
	stdoutBytes, _ := io.ReadAll(rOut)
	stderrBytes, _ := io.ReadAll(rErr)

	if runErr != nil {
		t.Fatalf("RunE: %v", runErr)
	}
	if string(stdoutBytes) != realCSV {
		t.Errorf("'{'-prefixed real CSV must stream through byte-identical, got: %q, want: %q", stdoutBytes, realCSV)
	}
	for _, line := range strings.Split(string(stderrBytes), "\n") {
		if strings.HasPrefix(line, `{"error"`) {
			t.Errorf("must not emit an A3 envelope for a successful '{'-prefixed CSV export, got: %q", line)
		}
	}
}

// TestQueryCSV_HTTPErrorIsTypedWithDB pins carried finding B (Wave 1
// review): a --csv PostStream failure must reach the error envelope like
// the JSON path does. The envelope is emitted once, by Execute, from the
// returned error — so that error must stay typed and carry the database.
func TestQueryCSV_HTTPErrorIsTypedWithDB(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"Unknown column 'stato' in 'field list'"}`))
	}))
	defer srv.Close()

	_, stderr, err := runMbx(t, "query", "SELECT stato FROM ordini", "--csv", "--database", "2", "--url", srv.URL, "--api-key", "k")
	if err == nil {
		t.Fatal("expected an error for a 400 response on the CSV export path")
	}
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected a *client.APIError in the chain, got %T: %v", err, err)
	}
	lines := envelopeLines(stderr)
	if len(lines) != 1 {
		t.Fatalf("expected exactly one envelope line, got %d: %q", len(lines), stderr)
	}
	if gjson.Get(lines[0], "error.kind").String() != "unknown_column" {
		t.Errorf("expected kind=unknown_column, got: %s", lines[0])
	}
	if gjson.Get(lines[0], "error.db").Int() != 2 {
		t.Errorf("expected error.db=2, got: %s", lines[0])
	}
}

// TestQueryCSV_200WithJSONErrorBodyIsAQueryError pins a real-world gap found
// via live smoke testing: Metabase's /api/dataset/csv endpoint responds 200
// (not a non-2xx status) with a JSON error body — not real CSV — when the
// QUERY ITSELF fails (e.g. a bad column). Before this, the JSON error
// payload silently streamed to stdout as if it were CSV data and the command
// exited 0. This is the MOST COMMON --csv failure shape in practice (any
// bad-SQL query), so it needed its own detection, separate from the non-2xx
// PostStream error path above.
func TestQueryCSV_200WithJSONErrorBodyIsAQueryError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Real Metabase behavior: 200 OK, JSON body, even on query failure.
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"error":"Unknown column 'bad_col' in 'field list'","error_type":"invalid-query","row_count":0,"data":{"rows":[],"cols":[]}}`))
	}))
	defer srv.Close()

	stdout, stderr, err := runMbx(t, "query", "SELECT bad_col FROM ordini", "--csv", "--database", "2", "--url", srv.URL, "--api-key", "k")
	if err == nil {
		t.Fatal("expected an error for a 200-with-JSON-error-body CSV response")
	}
	if stdout != "" {
		t.Errorf("the JSON error body must NOT be streamed to stdout as if it were CSV, got: %q", stdout)
	}
	var qe *queryError
	if !errors.As(err, &qe) {
		t.Fatalf("expected a *queryError, got %T: %v", err, err)
	}
	if qe.Kind != "unknown_column" || qe.Column != "bad_col" || qe.Table != "ordini" || qe.DB != 2 {
		t.Errorf("unexpected queryError: %+v", qe)
	}
	if got := exitCodeOf(err); got != 3 {
		t.Errorf("exit code = %d, want 3", got)
	}
	lines := envelopeLines(stderr)
	if len(lines) != 1 || gjson.Get(lines[0], "error.kind").String() != "unknown_column" {
		t.Errorf("expected exactly one unknown_column envelope, got: %q", lines)
	}
}
