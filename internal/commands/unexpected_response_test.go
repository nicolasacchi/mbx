package commands

// A 2xx response to a query endpoint that is not a query result — an SSO or
// proxy login page, a maintenance notice, an empty object, a truncated JSON
// document — used to pass for an empty success: `mbx query` printed
// {"columns":[],"row_count":0,"rows":[]} and exited 0, `cards execute`
// likewise, and `overview` reported the database as healthy. These tests pin
// that all three now fail with kind "unexpected_response".

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// nonResultBodies are 2xx bodies that carry no failure marker and no result.
// snippet is a piece of the body the error message must quote ("" for the
// empty body, where there is nothing to quote).
var nonResultBodies = []struct {
	name        string
	contentType string
	body        string
	snippet     string
}{
	{"sso login page", "text/html; charset=utf-8", "<!DOCTYPE html>\n<html>\n  <head><title>Sign in</title></head>\n  <body>Sign in to continue</body>\n</html>\n", "<html> <head><title>Sign in</title>"},
	{"maintenance notice", "application/json", `{"message":"maintenance"}`, `{"message":"maintenance"}`},
	{"empty object", "application/json", `{}`, `{}`},
	{"truncated json", "application/json", `{"status":"completed","row_count":2,"data":{"cols":[{"name":"n"}],"rows":[[1],[2`, `{"status":"completed","row_count":2`},
	{"json array", "application/json", `[1,2,3]`, `[1,2,3]`},
	{"empty body", "application/json", ``, ``},
}

// assertUnexpectedResponse checks one failed invocation: an error, exit 1,
// nothing on stdout, exactly one envelope of kind unexpected_response whose
// message is a single line quoting the body.
func assertUnexpectedResponse(t *testing.T, stdout, stderr string, err error, snippet string) gjson.Result {
	t.Helper()
	if err == nil {
		t.Fatalf("expected an error for a body that is not a query result, got stdout: %q", stdout)
	}
	if stdout != "" {
		t.Errorf("a non-result body must print nothing to stdout, got: %q", stdout)
	}
	if got := exitCodeOf(err); got != 1 {
		t.Errorf("exit code = %d, want 1", got)
	}
	lines := envelopeLines(stderr)
	if len(lines) != 1 {
		t.Fatalf("expected exactly one envelope line, got %d: %q", len(lines), stderr)
	}
	env := gjson.Get(lines[0], "error")
	if got := env.Get("kind").String(); got != "unexpected_response" {
		t.Errorf("kind = %q, want unexpected_response: %s", got, lines[0])
	}
	msg := env.Get("message").String()
	if !strings.Contains(msg, "not a query result") {
		t.Errorf("message should say what is wrong, got: %q", msg)
	}
	if snippet != "" && !strings.Contains(msg, snippet) {
		t.Errorf("message should quote the body (%q), got: %q", snippet, msg)
	}
	if strings.ContainsAny(msg, "\n\r\t") {
		t.Errorf("message must be a single line, got: %q", msg)
	}
	return env
}

func TestQuery_NonResultBodyIsUnexpectedResponse(t *testing.T) {
	for _, tc := range nonResultBodies {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			stdout, stderr, err := runMbx(t, "query", "SELECT COUNT(*) FROM ordini", "--database", "2", "--url", srv.URL, "--api-key", "k")
			env := assertUnexpectedResponse(t, stdout, stderr, err, tc.snippet)
			if got := env.Get("db").Int(); got != 2 {
				t.Errorf("db = %d, want 2", got)
			}
			if !strings.Contains(env.Get("message").String(), "POST /api/dataset") {
				t.Errorf("message should name the endpoint, got: %q", env.Get("message").String())
			}
			// The human line is the same message, not dressed up as a SQL error.
			if strings.HasPrefix(err.Error(), "query error:") {
				t.Errorf("an unexpected response is not a query error: %v", err)
			}
		})
	}
}

// TestQuery_Raw_NonResultBodyIsUnexpectedResponse: --raw goes through the
// same check — it must not print the login page as "the raw response".
func TestQuery_Raw_NonResultBodyIsUnexpectedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>Sign in</html>"))
	}))
	defer srv.Close()

	stdout, stderr, err := runMbx(t, "query", "SELECT 1", "--raw", "--database", "2", "--url", srv.URL, "--api-key", "k")
	assertUnexpectedResponse(t, stdout, stderr, err, "<html>Sign in</html>")
}

func TestCardsExecute_NonResultBodyIsUnexpectedResponse(t *testing.T) {
	for _, tc := range nonResultBodies {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				switch r.URL.Path {
				case "/api/card/53":
					_, _ = w.Write([]byte(`{"id":53,"database_id":2}`))
				default: // the card query, and the follow-up database probe
					w.Header().Set("Content-Type", tc.contentType)
					_, _ = w.Write([]byte(tc.body))
				}
			}))
			defer srv.Close()

			stdout, stderr, err := runMbx(t, "cards", "execute", "53", "--url", srv.URL, "--api-key", "k")
			env := assertUnexpectedResponse(t, stdout, stderr, err, tc.snippet)
			if !strings.Contains(env.Get("message").String(), "POST /api/card/53/query") {
				t.Errorf("message should name the endpoint, got: %q", env.Get("message").String())
			}
			// The follow-up probe got the same non-result: that is no verdict
			// on the database, so the "database unreachable" hint must not fire.
			if hint := env.Get("hint").String(); hint != "" {
				t.Errorf("no hint expected (the probe proved nothing about the database), got: %q", hint)
			}
			if strings.Contains(stderr, "unreachable") {
				t.Errorf("the database must not be called unreachable: %q", stderr)
			}
		})
	}
}

// TestOverview_NonResultProbeIsNotHealthy: the per-database SELECT 1 probe
// shares the check, so a login page in place of the probe's answer is
// ok:false — not "ok": true as before.
func TestOverview_NonResultProbeIsNotHealthy(t *testing.T) {
	for _, tc := range nonResultBodies {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/database":
					_, _ = w.Write([]byte(`{"data":[{"id":2,"name":"Example Replica","engine":"mysql"},{"id":7,"name":"Healthy","engine":"postgres"}]}`))
				case "/api/user/current":
					_, _ = w.Write([]byte(`{"id":1,"email":"x@example.com","common_name":"X","is_superuser":true}`))
				case "/api/dataset":
					var body struct {
						Database int `json:"database"`
					}
					_ = json.NewDecoder(r.Body).Decode(&body)
					if body.Database == 7 {
						_, _ = w.Write([]byte(datasetBody(1)))
						return
					}
					w.Header().Set("Content-Type", tc.contentType)
					_, _ = w.Write([]byte(tc.body))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			stdout, stderr, err := runMbx(t, "overview", "--json", "--url", srv.URL, "--api-key", "k")
			if err != nil {
				t.Fatalf("overview reports a bad database in its JSON, not as a failed command: %v\n%s", err, stderr)
			}
			bad := gjson.Get(stdout, `database_health.#(id==2)`)
			if !bad.Exists() {
				t.Fatalf("no database_health entry for database 2:\n%s", stdout)
			}
			if bad.Get("ok").Bool() {
				t.Errorf("database 2 answered the probe with a non-result body and must be ok:false:\n%s", bad.Raw)
			}
			if got := bad.Get("kind").String(); got != "unexpected_response" {
				t.Errorf("kind = %q, want unexpected_response:\n%s", got, bad.Raw)
			}
			if msg := bad.Get("error").String(); !strings.Contains(msg, "not a query result") || !strings.Contains(msg, tc.snippet) {
				t.Errorf("error should say what came back, got: %q", msg)
			}
			// The control: a real result on the same server is still healthy.
			if good := gjson.Get(stdout, `database_health.#(id==7)`); !good.Get("ok").Bool() || good.Get("kind").Exists() {
				t.Errorf("database 7 returned a real result and must be ok:true with no kind:\n%s", good.Raw)
			}
		})
	}
}

// TestCheckQueryResponse covers the shared definition of "this is a query
// result" directly, including the shapes that must keep passing.
func TestCheckQueryResponse(t *testing.T) {
	ok := []string{
		datasetBody(0),
		datasetBody(3),
		`{"row_count":1,"data":{"rows":[[1]],"cols":[]}}`, // no status: data.rows is enough
		`{"data":{"rows":[]}}`,
		`{"status":"completed"}`, // no data: status is enough
		"  " + datasetBody(1) + "\n",
	}
	for _, body := range ok {
		if err := checkQueryResponse([]byte(body), 2, "SELECT 1", "POST /api/dataset"); err != nil {
			t.Errorf("a query result must pass, got %v for %s", err, body)
		}
	}

	bad := []string{
		``, `   `, `{}`, `[]`, `null`, `"completed"`, `42`,
		`<html>Sign in</html>`,
		`{"message":"maintenance"}`,
		`{"status":"running"}`,
		`{"data":{"rows":"none"}}`, // rows is not an array
		`{"data":{"cols":[]}}`,
		`{"status":"completed","data":{"rows":[[1],[2`, // truncated
		`{"status":"completed"} trailing`,
	}
	for _, body := range bad {
		err := checkQueryResponse([]byte(body), 2, "SELECT 1", "POST /api/dataset")
		qe, isQE := err.(*queryError)
		if !isQE {
			t.Errorf("expected a *queryError for %q, got %T: %v", body, err, err)
			continue
		}
		if qe.Kind != "unexpected_response" || qe.ExitCode() != 1 || qe.DB != 2 {
			t.Errorf("%q: kind=%q exit=%d db=%d, want unexpected_response / 1 / 2", body, qe.Kind, qe.ExitCode(), qe.DB)
		}
		if env := buildErrorEnvelope(err); env.Kind != "unexpected_response" || env.Message != qe.Message {
			t.Errorf("%q: unexpected envelope %+v", body, env)
		}
	}

	// A failure marker still wins over the shape check: these are query
	// errors, classified as before, not unexpected responses.
	for body, kind := range map[string]string{
		deadDBBody:                 "query_error",
		failedBody:                 "unknown_column",
		`{"error":"boom"}`:         "query_error",
		`{"status":"failed"}`:      "query_error",
		`{"error":"x","data":{}} `: "query_error",
	} {
		err := checkQueryResponse([]byte(body), 2, "", "POST /api/dataset")
		if qe, isQE := err.(*queryError); !isQE || qe.Kind != kind {
			t.Errorf("%s: want a %s queryError, got %v", body, kind, err)
		}
	}
}

func TestBodySnippet(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"   \n\t ", ""},
		{"{}", "{}"},
		{"  <html>\n\n  <body>\tSign   in</body>\r\n</html>\n", "<html> <body> Sign in</body> </html>"},
		{"a\x00b\x1bc", "abc"},           // control bytes dropped
		{"ok\xff\xfe!", "ok!"},           // invalid UTF-8 dropped
		{"perché — già", "perché — già"}, // multi-byte text kept intact
	}
	for _, tc := range cases {
		if got := bodySnippet([]byte(tc.in)); got != tc.want {
			t.Errorf("bodySnippet(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Long bodies are cut at about bodySnippetMax bytes, on a rune boundary,
	// and marked as cut.
	for _, long := range []string{
		strings.Repeat("x", 5000),
		strings.Repeat("è", 5000),               // 2-byte runes
		strings.Repeat("<p>Sign in</p>\n", 500), // whitespace to collapse
	} {
		got := bodySnippet([]byte(long))
		if !strings.HasSuffix(got, "…") {
			t.Errorf("a cut snippet must end in …, got %q", got)
		}
		if n := len(strings.TrimSuffix(got, "…")); n > bodySnippetMax || n < bodySnippetMax-16 {
			t.Errorf("snippet is %d bytes, want about %d", n, bodySnippetMax)
		}
		if !utf8.ValidString(got) {
			t.Errorf("snippet was cut inside a rune: %q", got)
		}
		if strings.ContainsAny(got, "\n\r\t") {
			t.Errorf("snippet must be a single line: %q", got)
		}
	}
	// Exactly at the limit: not cut, no marker.
	if exact := strings.Repeat("x", bodySnippetMax); bodySnippet([]byte(exact)) != exact {
		t.Errorf("a body of exactly %d bytes must be quoted whole", bodySnippetMax)
	}
}
