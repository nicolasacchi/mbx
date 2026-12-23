package commands

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// TestCardsExecute_EchoesAuthoritativeDatabase: The database in the answer, not
// the one in the alias file, is echoed.
func TestCardsExecute_EchoesAuthoritativeDatabase(t *testing.T) {
	resetDBListCacheForTest()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/card/101/query":
			_, _ = w.Write([]byte(`{"database_id":2,"row_count":1,"running_time":10,"data":{"cols":[{"name":"n"}],"rows":[[1]]}}`))
		case "/api/database":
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

	runErr := cardsExecuteCmd.RunE(cardsExecuteCmd, []string{"101"})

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

// TestCardsExecute_UnreachableDBHint: When the card fails and its database does
// not answer either, the error names the database.
func TestCardsExecute_UnreachableDBHint(t *testing.T) {
	resetDBListCacheForTest()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/card/101/query":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"query failed"}`))
		case "/api/card/101":
			_, _ = w.Write([]byte(`{"id":101,"database_id":14,"name":"signups"}`))
		case "/api/dataset":
			// The follow-up health probe against database_id=14 — also dead.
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

	runErr := cardsExecuteCmd.RunE(cardsExecuteCmd, []string{"101"})

	if runErr == nil {
		t.Fatal("expected an error when the card query fails")
	}
	if !strings.Contains(runErr.Error(), "card's database_id=14 unreachable") {
		t.Errorf("expected the unreachable-DB hint in the error, got: %v", runErr)
	}
}

// TestCardsExecute_NoHintWhenDBIsHealthy pins the negative case: a card
// query failure whose database probes healthy must NOT get the
// unreachable-DB hint appended — that would misdirect a genuine SQL/card
// bug as a database outage.
func TestCardsExecute_NoHintWhenDBIsHealthy(t *testing.T) {
	resetDBListCacheForTest()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/card/101/query":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"Unknown column 'x'"}`))
		case "/api/card/101":
			_, _ = w.Write([]byte(`{"id":101,"database_id":2,"name":"orders-by-status"}`))
		case "/api/dataset":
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

	runErr := cardsExecuteCmd.RunE(cardsExecuteCmd, []string{"101"})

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

// TestCardsExport_CSV_200WithJSONErrorBodyRoutesThroughEnvelope: Metabase
// answers a failed export with 200 and a JSON body, which must not go out as
// data.
func TestCardsExport_CSV_200WithJSONErrorBodyRoutesThroughEnvelope(t *testing.T) {
	resetCardsExportFlags(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"error":"Unknown column 'bad_col' in 'field list'","error_type":"invalid-query"}`))
	}))
	defer srv.Close()

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()
	cardsExportFormat = "csv"

	origStdout, origStderr := os.Stdout, os.Stderr
	rOut, wOut, _ := os.Pipe()
	rErr, wErr, _ := os.Pipe()
	os.Stdout, os.Stderr = wOut, wErr

	runErr := cardsExportCmd.RunE(cardsExportCmd, []string{"101"})

	wOut.Close()
	wErr.Close()
	os.Stdout, os.Stderr = origStdout, origStderr
	stdoutBytes, _ := io.ReadAll(rOut)
	stderrBytes, _ := io.ReadAll(rErr)

	if runErr == nil {
		t.Fatal("expected an error for a 200-with-JSON-error-body export response")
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

// TestCardsExport_JSON_LegitCurlyBodyStreamsThroughUnchanged: A JSON export may
// start with '{' too: only an "error" key makes it an error.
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

	runErr := cardsExportCmd.RunE(cardsExportCmd, []string{"101"})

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
