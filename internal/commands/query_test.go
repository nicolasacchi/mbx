package commands

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/spf13/cobra"
	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/client"
)

func TestSimplifyQueryResponse_Basic(t *testing.T) {
	resp := []byte(`{"row_count":2,"running_time":23,"database_id":2,"data":{"cols":[{"name":"orders"}],"rows":[[1234],[42]]}}`)
	out := simplifyQueryResponse(resp, rowLimit{})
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

func TestSimplifyQueryResponse_NoRows(t *testing.T) {
	resp := []byte(`{"row_count":0,"running_time":1,"database_id":2,"data":{"cols":[]}}`)
	out := simplifyQueryResponse(resp, rowLimit{})
	if gjson.GetBytes(out, "rows").String() != "[]" {
		t.Errorf("expected empty rows array when data.rows absent: %s", out)
	}
}

// TestQueryCSV_StreamsThroughExportEndpoint: --csv uses the export endpoint, not
// the display-limited one.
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

// TestQueryCSV_CurlyPrefixedRealCSVStreamsThroughUnchanged: A CSV can start with
// '{' (a column named "{x}"): it must go out unchanged.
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
			t.Errorf("must not emit an envelope for a successful '{'-prefixed CSV export, got: %q", line)
		}
	}
}

// TestQueryCSV_ErrorRoutesThroughEnvelope: A failed export gets the same
// envelope as a failed query.
func TestQueryCSV_ErrorRoutesThroughEnvelope(t *testing.T) {
	useGotchas(t, gotchasFixture)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"Unknown column 'status_text' in 'field list'"}`))
	}))
	defer srv.Close()

	origURL, origKey, origDB, origCSV := urlFlag, apiKeyFlag, databaseFlag, queryCSVFlag
	urlFlag, apiKeyFlag, databaseFlag, queryCSVFlag = srv.URL, "test-key", "2", true
	defer func() {
		urlFlag, apiKeyFlag, databaseFlag, queryCSVFlag = origURL, origKey, origDB, origCSV
	}()

	origStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stderr = w

	runErr := queryCmd.RunE(queryCmd, []string{"SELECT status_text FROM orders"})

	w.Close()
	os.Stderr = origStderr
	stderrBytes, _ := io.ReadAll(r)

	if runErr == nil {
		t.Fatal("expected an error for a 400 response on the CSV export path")
	}
	// Other lines (the database, gotcha warnings) may come first.
	var envelopeLine string
	for _, line := range strings.Split(string(stderrBytes), "\n") {
		if strings.HasPrefix(line, `{"error"`) {
			envelopeLine = line
			break
		}
	}
	if envelopeLine == "" {
		t.Fatalf("expected a stderr line starting with {\"error\": (the envelope), got: %q", stderrBytes)
	}
	if !gjson.Get(envelopeLine, "error.kind").Exists() {
		t.Errorf("expected an \"error.kind\" key in the envelope, got: %s", envelopeLine)
	}
	if gjson.Get(envelopeLine, "error.db").Int() != 2 {
		t.Errorf("expected error.db=2, got: %s", envelopeLine)
	}
}

// TestQueryCSV_200WithJSONErrorBodyRoutesThroughEnvelope: Metabase answers a
// failed export with 200 and a JSON body, which must not go out as CSV.
func TestQueryCSV_200WithJSONErrorBodyRoutesThroughEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Real Metabase behavior: 200 OK, JSON body, even on query failure.
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"error":"Unknown column 'bad_col' in 'field list'","error_type":"invalid-query","row_count":0,"data":{"rows":[],"cols":[]}}`))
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

	runErr := queryCmd.RunE(queryCmd, []string{"SELECT bad_col FROM orders"})

	wOut.Close()
	wErr.Close()
	os.Stdout, os.Stderr = origStdout, origStderr
	stdoutBytes, _ := io.ReadAll(rOut)
	stderrBytes, _ := io.ReadAll(rErr)

	if runErr == nil {
		t.Fatal("expected an error for a 200-with-JSON-error-body CSV response")
	}
	if len(stdoutBytes) != 0 {
		t.Errorf("the JSON error body must NOT be streamed to stdout as if it were CSV, got: %q", stdoutBytes)
	}
	var envelopeLine string
	for _, line := range strings.Split(string(stderrBytes), "\n") {
		if strings.HasPrefix(line, `{"error"`) {
			envelopeLine = line
			break
		}
	}
	if envelopeLine == "" {
		t.Fatalf("expected an envelope line on stderr, got: %q", stderrBytes)
	}
	if gjson.Get(envelopeLine, "error.kind").String() != "unknown_column" {
		t.Errorf("expected kind=unknown_column, got: %s", envelopeLine)
	}
}

// TestEmitErrorEnvelope_SandboxHintForRemoteHost: A network failure against a
// remote host names the host and the sandbox flag.
func TestEmitErrorEnvelope_SandboxHintForRemoteHost(t *testing.T) {
	err := &client.APIError{
		StatusCode: 0,
		Method:     "POST",
		URL:        "https://bi.example.org:8443/api/dataset",
		Cause:      &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
	}

	origStderr := os.Stderr
	r, w, perr := os.Pipe()
	if perr != nil {
		t.Fatalf("os.Pipe: %v", perr)
	}
	os.Stderr = w

	emitErrorEnvelope(err, nil, 2, "SELECT 1")

	w.Close()
	os.Stderr = origStderr
	stderrBytes, _ := io.ReadAll(r)

	var line string
	for _, l := range strings.Split(string(stderrBytes), "\n") {
		if strings.HasPrefix(l, `{"error"`) {
			line = l
			break
		}
	}
	if line == "" {
		t.Fatalf("expected an envelope line, got: %q", stderrBytes)
	}
	if gjson.Get(line, "error.kind").String() != "network" {
		t.Fatalf("expected kind=network, got: %s", line)
	}
	hint := gjson.Get(line, "error.hint").String()
	if !strings.Contains(hint, "dangerouslyDisableSandbox") {
		t.Errorf("expected the hint to name dangerouslyDisableSandbox, got: %q", hint)
	}
	if !strings.Contains(hint, "bi.example.org") {
		t.Errorf("expected the hint to name the host, got: %q", hint)
	}
}

// TestEmitErrorEnvelope_NoSandboxHintForLocalHost pins the negative case: a
// network-class failure against a local Metabase (e.g. the
// test's --url localhost:9) must not get the sandbox
// hint — it would misdirect the reader.
func TestEmitErrorEnvelope_NoSandboxHintForLocalHost(t *testing.T) {
	err := &client.APIError{
		StatusCode: 0,
		Method:     "POST",
		URL:        "https://localhost:9/api/dataset",
		Cause:      &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
	}

	origStderr := os.Stderr
	r, w, perr := os.Pipe()
	if perr != nil {
		t.Fatalf("os.Pipe: %v", perr)
	}
	os.Stderr = w

	emitErrorEnvelope(err, nil, 2, "SELECT 1")

	w.Close()
	os.Stderr = origStderr
	stderrBytes, _ := io.ReadAll(r)

	var line string
	for _, l := range strings.Split(string(stderrBytes), "\n") {
		if strings.HasPrefix(l, `{"error"`) {
			line = l
			break
		}
	}
	if line == "" {
		t.Fatalf("expected an envelope line, got: %q", stderrBytes)
	}
	if gjson.Get(line, "error.hint").Exists() {
		t.Errorf("expected no hint for a non-prod host, got: %s", line)
	}
}

// The SQL is positional; --sql is an alias for it, and giving both is refused.
func TestQuerySQL(t *testing.T) {
	cases := []struct {
		argv    []string
		want    string
		wantErr string
	}{
		{[]string{"SELECT 1"}, "SELECT 1", ""},
		{[]string{"--sql", "SELECT 2"}, "SELECT 2", ""},
		{[]string{"SELECT 1", "--sql", "SELECT 2"}, "", "not both"},
		{[]string{}, "", "accepts 1 arg"},
		{[]string{"a", "b"}, "", "accepts 1 arg"},
	}
	for _, tc := range cases {
		cmd := &cobra.Command{Use: "query", Args: queryArgs}
		addQuerySQLFlag(cmd)
		if err := cmd.ParseFlags(tc.argv); err != nil {
			t.Fatalf("%q: %v", tc.argv, err)
		}
		args := cmd.Flags().Args()
		err := cmd.ValidateArgs(args)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%q: err = %v, want %q", tc.argv, err, tc.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", tc.argv, err)
			continue
		}
		if got := querySQL(cmd, args); got != tc.want {
			t.Errorf("%q: sql = %q, want %q", tc.argv, got, tc.want)
		}
	}
	if queryCmd.Flags().Lookup("sql") == nil {
		t.Error("query must register --sql")
	}
}
