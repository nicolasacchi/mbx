package commands

// The single dataset path: every native-query command must turn a failure
// carried in an HTTP-202 body into a typed *queryError instead of printing
// an empty result and exiting 0.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/client"
)

// failedDatasetServer answers every request the way Metabase answers a query
// against a database it cannot reach: 202 with the failure in the body.
func failedDatasetServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

const deadDBBody = `{"status":"failed","error":"Failed to create connection","row_count":0,"data":{"rows":[],"cols":[]}}`

func TestBodyQueryError(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		sql      string
		wantNil  bool
		wantKind string
		wantCode int
		wantMsg  string
	}{
		{name: "completed", body: `{"status":"completed","row_count":0,"data":{"rows":[],"cols":[]}}`, wantNil: true},
		{name: "no status", body: `{"row_count":1,"data":{"rows":[[1]],"cols":[]}}`, wantNil: true},
		{name: "dead database", body: deadDBBody,
			wantKind: "query_error", wantCode: 1, wantMsg: "Failed to create connection"},
		{name: "status failed without error", body: `{"status":"failed","data":{"rows":[],"cols":[]}}`,
			wantKind: "query_error", wantCode: 1, wantMsg: "query status failed"},
		{name: "error without status", body: `{"error":"syntax error near FROM","error_type":"invalid-query"}`,
			wantKind: "invalid_query", wantCode: 3, wantMsg: "syntax error near FROM"},
		{name: "unknown column", body: failedBody, sql: "SELECT stato FROM ordini",
			wantKind: "unknown_column", wantCode: 3, wantMsg: "Unknown column 'stato' in 'field list'"},
		{name: "unknown table", body: `{"status":"failed","error":"Table 'db.nope' doesn't exist"}`,
			wantKind: "unknown_table", wantCode: 3, wantMsg: "Table 'db.nope' doesn't exist"},
		// "doesn't exist" alone is not an unknown table: this is about an
		// index, on a table that is real. It used to be classified
		// unknown_table (exit 3) on the loose substring match.
		{name: "missing index is not an unknown table", body: `{"status":"failed","error":"Key 'idx_foo' doesn't exist in table 'ordini'"}`,
			wantKind: "query_error", wantCode: 1, wantMsg: "Key 'idx_foo' doesn't exist in table 'ordini'"},
		{name: "missing index reported as invalid-query", body: `{"status":"failed","error":"Key 'idx_foo' doesn't exist in table 'ordini'","error_type":"invalid-query"}`,
			wantKind: "invalid_query", wantCode: 3, wantMsg: "Key 'idx_foo' doesn't exist in table 'ordini'"},
		{name: "other things that don't exist", body: `{"status":"failed","error":"FUNCTION db.nope doesn't exist"}`,
			wantKind: "query_error", wantCode: 1, wantMsg: "FUNCTION db.nope doesn't exist"},
		{name: "unknown table, unquoted", body: `{"status":"failed","error":"Table db.nope doesn't exist","error_type":"invalid-query"}`,
			wantKind: "unknown_table", wantCode: 3, wantMsg: "Table db.nope doesn't exist"},
	}
	for _, tc := range cases {
		qe := bodyQueryError([]byte(tc.body), 2, tc.sql)
		if tc.wantNil {
			if qe != nil {
				t.Errorf("%s: expected no error, got %v", tc.name, qe)
			}
			continue
		}
		if qe == nil {
			t.Errorf("%s: expected a queryError", tc.name)
			continue
		}
		if qe.Kind != tc.wantKind || qe.Message != tc.wantMsg || qe.ExitCode() != tc.wantCode || qe.DB != 2 {
			t.Errorf("%s: got kind=%q msg=%q exit=%d db=%d", tc.name, qe.Kind, qe.Message, qe.ExitCode(), qe.DB)
		}
		if qe.Error() != "query error: "+tc.wantMsg {
			t.Errorf("%s: Error() = %q", tc.name, qe.Error())
		}
	}

	qe := bodyQueryError([]byte(failedBody), 2, "SELECT stato FROM ordini")
	if qe.Table != "ordini" || qe.Column != "stato" || qe.Hint == "" {
		t.Errorf("expected table/column and the curated hint, got %+v", qe)
	}
	if qe := bodyQueryError([]byte(`{"error":"Table 'db.nope' doesn't exist"}`), 2, ""); qe.Table != "db.nope" {
		t.Errorf("expected the table from the message, got %+v", qe)
	}
	// The index message names a real table: it must not end up in the
	// envelope's table field as if it were the missing one.
	if qe := bodyQueryError([]byte(`{"error":"Key 'idx_foo' doesn't exist in table 'ordini'"}`), 2, "SELECT 1 FROM ordini"); qe.Table != "" {
		t.Errorf("a missing index must not set the unknown-table field, got %+v", qe)
	}
}

// TestQuery_MissingIndexIsNotUnknownTable is the same classification seen
// from the outside: the envelope kind and the exit code of `mbx query`.
func TestQuery_MissingIndexIsNotUnknownTable(t *testing.T) {
	srv := failedDatasetServer(t, `{"status":"failed","error":"Key 'idx_foo' doesn't exist in table 'ordini'","data":{"rows":[],"cols":[]}}`)

	stdout, stderr, err := runMbx(t, "query", "SELECT * FROM ordini FORCE INDEX (idx_foo)", "--database", "2", "--url", srv.URL, "--api-key", "k")
	if err == nil {
		t.Fatalf("expected an error, got stdout: %q", stdout)
	}
	lines := envelopeLines(stderr)
	if len(lines) != 1 {
		t.Fatalf("expected exactly one envelope line, got %d: %q", len(lines), stderr)
	}
	if got := gjson.Get(lines[0], "error.kind").String(); got != "query_error" {
		t.Errorf("kind = %q, want query_error (not unknown_table): %s", got, lines[0])
	}
	if gjson.Get(lines[0], "error.table").Exists() {
		t.Errorf("no table field expected: %s", lines[0])
	}
	if got := exitCodeOf(err); got != 1 {
		t.Errorf("exit code = %d, want 1", got)
	}
}

// TestRunDataset_HTTPErrorKeepsTypeAndDB pins that an HTTP-level failure
// stays a *client.APIError (kind, exit code) and gains the database id for
// the envelope.
func TestRunDataset_HTTPErrorKeepsTypeAndDB(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	c := client.New(srv.URL, "k", "", false, 5*time.Second)

	_, err := runDataset(context.Background(), c, 34, "SELECT 1", 0)
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected a *client.APIError in the chain, got %T: %v", err, err)
	}
	if got := exitCodeOf(err); got != 2 {
		t.Errorf("exit code = %d, want 2", got)
	}
	if env := buildErrorEnvelope(err); env.Kind != "auth_failed" || env.DB != 34 {
		t.Errorf("unexpected envelope: %+v", env)
	}
}

// TestSchema_FailedBodyIsAnError pins the fix for `schema` printing
// {"columns":[],"rows":[],"row_count":0} and exiting 0 when the database is
// dead.
func TestSchema_FailedBodyIsAnError(t *testing.T) {
	srv := failedDatasetServer(t, deadDBBody)

	stdout, stderr, err := runMbx(t, "schema", "ordini", "--database", "34", "--url", srv.URL, "--api-key", "k")
	if err == nil {
		t.Fatalf("expected an error, got stdout: %q", stdout)
	}
	if stdout != "" {
		t.Errorf("a failed query must print nothing to stdout, got: %q", stdout)
	}
	var qe *queryError
	if !errors.As(err, &qe) {
		t.Fatalf("expected a *queryError, got %T: %v", err, err)
	}
	if qe.Kind != "query_error" || qe.DB != 34 {
		t.Errorf("unexpected queryError: %+v", qe)
	}
	if got := exitCodeOf(err); got == 0 {
		t.Errorf("exit code = %d, want non-zero", got)
	}
	lines := envelopeLines(stderr)
	if len(lines) != 1 || gjson.Get(lines[0], "error.db").Int() != 34 {
		t.Errorf("expected exactly one envelope carrying db=34, got: %q", lines)
	}
}

// TestActivityRecent_FailedBodyIsAnError is the same fix for
// `activity recent`.
func TestActivityRecent_FailedBodyIsAnError(t *testing.T) {
	srv := failedDatasetServer(t, `{"status":"failed","error":"ERROR: relation \"query_execution\" does not exist","error_type":"invalid-query"}`)

	stdout, stderr, err := runMbx(t, "activity", "recent", "--database", "60", "--url", srv.URL, "--api-key", "k")
	if err == nil {
		t.Fatalf("expected an error, got stdout: %q", stdout)
	}
	if stdout != "" {
		t.Errorf("a failed query must print nothing to stdout, got: %q", stdout)
	}
	var qe *queryError
	if !errors.As(err, &qe) {
		t.Fatalf("expected a *queryError, got %T: %v", err, err)
	}
	if qe.Kind != "invalid_query" || qe.DB != 60 {
		t.Errorf("unexpected queryError: %+v", qe)
	}
	if got := exitCodeOf(err); got != 3 {
		t.Errorf("exit code = %d, want 3", got)
	}
	if lines := envelopeLines(stderr); len(lines) != 1 {
		t.Errorf("expected exactly one envelope, got: %q", lines)
	}
}

// TestOrdiniKPI_FailedStatusWithoutErrorField pins the half of the body
// check `ordini-kpi` and `query` were missing: status "failed" with no
// "error" string.
func TestOrdiniKPI_FailedStatusWithoutErrorField(t *testing.T) {
	srv := failedDatasetServer(t, `{"status":"failed","data":{"rows":[],"cols":[]}}`)

	for _, args := range [][]string{
		{"ordini-kpi", "--database", "2", "--url", srv.URL, "--api-key", "k"},
		{"query", "SELECT 1", "--database", "2", "--url", srv.URL, "--api-key", "k"},
	} {
		stdout, _, err := runMbx(t, args...)
		var qe *queryError
		if !errors.As(err, &qe) {
			t.Errorf("%s: expected a *queryError, got %T: %v (stdout %q)", args[0], err, err, stdout)
		}
	}
}

// TestExitCode_UnknownColumnBodyError pins exit code 3 for a SQL mistake
// reported in a 202 body, asserted through the ExitCode() interface the way
// cmd/mbx/main.go dispatches it.
func TestExitCode_UnknownColumnBodyError(t *testing.T) {
	srv := failedDatasetServer(t, failedBody)

	_, _, err := runMbx(t, "query", "SELECT stato FROM ordini", "--database", "2", "--url", srv.URL, "--api-key", "k")
	var ec interface{ ExitCode() int }
	if !errors.As(err, &ec) {
		t.Fatalf("expected an error with ExitCode(), got %T: %v", err, err)
	}
	if got := ec.ExitCode(); got != 3 {
		t.Errorf("ExitCode() = %d, want 3", got)
	}
}

// TestValidationErrors_AreTyped pins the plain usage errors that became
// *validationError (exit 3) — each is rejected before any request.
func TestValidationErrors_AreTyped(t *testing.T) {
	srv := failIfCalled(t)
	defer srv.Close()
	creds := []string{"--url", srv.URL, "--api-key", "k"}
	// The "missing --name/--sql" cases need those flags at their defaults,
	// whatever an earlier test left in them.
	resetCardsCreateFlags(t)
	cardsCreateName, cardsCreateSQL = "", ""

	cases := [][]string{
		{"cards", "create", "--sql", "SELECT 1", "--yes"},
		{"cards", "create", "--name", "x", "--yes"},
		{"cards", "export", "53", "--format", "pdf"},
		{"ordini-kpi", "--window", "yesterday", "--database", "2"},
		{"schema", "ordini; DROP", "--database", "2"},
		{"schema"},
		{"activity", "recent", "--since", "1; DROP"},
	}
	for _, args := range cases {
		_, stderr, err := runMbx(t, append(args, creds...)...)
		name := strings.Join(args, " ")
		var ve *validationError
		if !errors.As(err, &ve) {
			t.Errorf("%s: expected a *validationError, got %T: %v", name, err, err)
			continue
		}
		if got := exitCodeOf(err); got != 3 {
			t.Errorf("%s: exit code = %d, want 3", name, got)
		}
		lines := envelopeLines(stderr)
		if len(lines) != 1 || gjson.Get(lines[0], "error.kind").String() != "validation" {
			t.Errorf("%s: expected one validation envelope, got: %q", name, lines)
		}
	}
}
