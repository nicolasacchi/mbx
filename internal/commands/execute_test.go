package commands

// Tests that drive the whole CLI through Execute() — the only place the
// structured error envelope is emitted — plus the helpers they share.

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/nicolasacchi/clicore/cierrors"
	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/client"
	"github.com/nicolasacchi/mbx/internal/config"
)

// setAgentMode pins agent mode on or off for a test. The test process may
// itself run under CLAUDECODE=1, so any test whose result depends on the
// agent row cap must call this.
func setAgentMode(t *testing.T, on bool) {
	t.Helper()
	t.Setenv("CLAUDECODE", "")
	t.Setenv("MBX_AGENT_MODE", "")
	if on {
		t.Setenv("MBX_AGENT_MODE", "1")
	}
}

// runMbx runs `mbx <args>` in-process through Execute(), exactly as main
// does, and returns what it wrote to stdout and stderr plus Execute's error.
// Config and credentials are isolated from the developer's environment; pass
// --url/--api-key in args. Every flag named in args is reset to its default
// afterwards, so parsed flag state does not leak into the next test.
func runMbx(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	isolateConfigEnv(t)
	return executeMbx(t, args...)
}

// executeMbx is runMbx without the config isolation, for a test that has
// already called isolateConfigEnv and seeded the config dir (e.g. aliases).
func executeMbx(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	t.Setenv("MBX_CONFIRM", "")
	resetDBListCacheForTest()

	origOut, origErr := os.Stdout, os.Stderr
	rOut, wOut, pErr := os.Pipe()
	if pErr != nil {
		t.Fatalf("os.Pipe: %v", pErr)
	}
	rErr, wErr, pErr := os.Pipe()
	if pErr != nil {
		t.Fatalf("os.Pipe: %v", pErr)
	}
	os.Stdout, os.Stderr = wOut, wErr
	outCh, errCh := make(chan string), make(chan string)
	go func() { b, _ := io.ReadAll(rOut); outCh <- string(b) }()
	go func() { b, _ := io.ReadAll(rErr); errCh <- string(b) }()

	rootCmd.SetArgs(args)
	err = Execute()

	wOut.Close()
	wErr.Close()
	os.Stdout, os.Stderr = origOut, origErr
	stdout, stderr = <-outCh, <-errCh
	resetParsedFlags(args)
	return stdout, stderr, err
}

// resetParsedFlags puts every --flag named in args back to its default value
// and clears its Changed bit, on the command args resolve to.
func resetParsedFlags(args []string) {
	leaf, _, err := rootCmd.Find(args)
	if err != nil || leaf == nil {
		leaf = rootCmd
	}
	for _, a := range args {
		if !strings.HasPrefix(a, "--") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		f := leaf.Flags().Lookup(name)
		if f == nil {
			continue
		}
		if sv, ok := f.Value.(interface{ Replace([]string) error }); ok {
			_ = sv.Replace(nil) // repeatable flags: Set would append
		} else {
			_ = f.Value.Set(f.DefValue)
		}
		f.Changed = false
	}
}

// envelopeLines returns the stderr lines that are error envelopes.
func envelopeLines(stderr string) []string {
	var out []string
	for _, line := range strings.Split(stderr, "\n") {
		if strings.HasPrefix(line, `{"error":`) {
			out = append(out, line)
		}
	}
	return out
}

// exitCodeOf mirrors cmd/mbx/main.go's exitCode.
func exitCodeOf(err error) int {
	var ec interface{ ExitCode() int }
	if errors.As(err, &ec) {
		return ec.ExitCode()
	}
	return 1
}

// datasetBody builds a successful /api/dataset-shaped response with n
// one-column rows.
func datasetBody(n int) string {
	rows := make([]string, n)
	for i := range rows {
		rows[i] = fmt.Sprintf("[%d]", i)
	}
	return fmt.Sprintf(`{"status":"completed","row_count":%d,"running_time":5,"database_id":2,"data":{"cols":[{"name":"n"}],"rows":[%s]}}`,
		n, strings.Join(rows, ","))
}

const failedBody = `{"status":"failed","error":"Unknown column 'stato' in 'field list'","error_type":"invalid-query","row_count":0,"data":{"rows":[],"cols":[]}}`

// TestExecute_CardsExecuteFailure_OneEnvelope pins that `cards execute`
// (which printed no envelope at all before) now emits exactly one, with the
// failure taken from the 202 body.
func TestExecute_CardsExecuteFailure_OneEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/card/53/query":
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(failedBody))
		case "/api/card/53":
			_, _ = w.Write([]byte(`{"id":53,"database_id":2}`))
		case "/api/dataset": // the follow-up health probe: database is fine
			_, _ = w.Write([]byte(datasetBody(1)))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	stdout, stderr, err := runMbx(t, "cards", "execute", "53", "--url", srv.URL, "--api-key", "k")
	if err == nil {
		t.Fatal("expected an error for a status:failed card query")
	}
	if stdout != "" {
		t.Errorf("a failed query must print nothing to stdout, got: %q", stdout)
	}
	lines := envelopeLines(stderr)
	if len(lines) != 1 {
		t.Fatalf("expected exactly one envelope line, got %d: %q", len(lines), stderr)
	}
	if got := gjson.Get(lines[0], "error.kind").String(); got != "unknown_column" {
		t.Errorf("kind = %q, want unknown_column: %s", got, lines[0])
	}
	if got := gjson.Get(lines[0], "error.column").String(); got != "stato" {
		t.Errorf("column = %q, want stato: %s", got, lines[0])
	}
	if got := exitCodeOf(err); got != 3 {
		t.Errorf("exit code = %d, want 3", got)
	}
}

// TestExecute_ValidationError_OneEnvelope pins that a client-side validation
// rejection gets an envelope too (kind "validation", exit 3), and makes no
// request.
func TestExecute_ValidationError_OneEnvelope(t *testing.T) {
	srv := failIfCalled(t)
	defer srv.Close()

	_, stderr, err := runMbx(t, "databases", "get", "1;DROP", "--url", srv.URL, "--api-key", "k")
	if err == nil {
		t.Fatal("expected a validation error")
	}
	lines := envelopeLines(stderr)
	if len(lines) != 1 {
		t.Fatalf("expected exactly one envelope line, got %d: %q", len(lines), stderr)
	}
	if got := gjson.Get(lines[0], "error.kind").String(); got != "validation" {
		t.Errorf("kind = %q, want validation: %s", got, lines[0])
	}
	if got := exitCodeOf(err); got != 3 {
		t.Errorf("exit code = %d, want 3", got)
	}
}

// TestExecute_QueryFailure_OneEnvelope pins that `query` — which used to
// emit its own envelope inline — still emits exactly one now that Execute
// does it, with the fields the inline version carried.
func TestExecute_QueryFailure_OneEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(failedBody))
	}))
	defer srv.Close()

	_, stderr, err := runMbx(t, "query", "SELECT stato FROM ordini", "--database", "2", "--url", srv.URL, "--api-key", "k")
	if err == nil {
		t.Fatal("expected an error")
	}
	lines := envelopeLines(stderr)
	if len(lines) != 1 {
		t.Fatalf("expected exactly one envelope line, got %d: %q", len(lines), stderr)
	}
	env := gjson.Get(lines[0], "error")
	if env.Get("kind").String() != "unknown_column" || env.Get("table").String() != "ordini" ||
		env.Get("column").String() != "stato" || env.Get("db").Int() != 2 {
		t.Errorf("unexpected envelope: %s", lines[0])
	}
	if env.Get("hint").String() == "" {
		t.Errorf("expected the curated ordini.stato hint: %s", lines[0])
	}
	if !strings.HasPrefix(err.Error(), "query error: Unknown column") {
		t.Errorf("human error wording changed: %v", err)
	}
}

// TestExecute_WriteLocked_Envelope pins that a refused write (a
// *cierrors.APIError, whose Kind is a field, not a method) is classified as
// write_locked in the envelope, exit 6, with no request sent.
func TestExecute_WriteLocked_Envelope(t *testing.T) {
	srv := failIfCalled(t)
	defer srv.Close()

	_, stderr, err := runMbx(t, "dashboards", "create", "--name", "x", "--url", srv.URL, "--api-key", "k")
	if err == nil {
		t.Fatal("expected a refusal without --yes")
	}
	lines := envelopeLines(stderr)
	if len(lines) != 1 {
		t.Fatalf("expected exactly one envelope line, got %d: %q", len(lines), stderr)
	}
	if got := gjson.Get(lines[0], "error.kind").String(); got != "write_locked" {
		t.Errorf("kind = %q, want write_locked: %s", got, lines[0])
	}
	if gjson.Get(lines[0], "error.hint").String() == "" {
		t.Errorf("expected the gate's hint in the envelope: %s", lines[0])
	}
	if got := exitCodeOf(err); got != 6 {
		t.Errorf("exit code = %d, want 6", got)
	}
}

// TestExecute_DryRunAndSuccess_NoEnvelope pins the two cases that must not
// emit an envelope: a successful command, and a --dry-run'd write.
func TestExecute_DryRunAndSuccess_NoEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"data":[{"id":2,"name":"Example Replica","engine":"mysql"}]}`))
	}))
	defer srv.Close()

	_, stderr, err := runMbx(t, "databases", "list", "--url", srv.URL, "--api-key", "k")
	if err != nil {
		t.Fatalf("databases list: %v", err)
	}
	if lines := envelopeLines(stderr); len(lines) != 0 {
		t.Errorf("a successful command must not emit an envelope: %q", lines)
	}

	_, stderr, err = runMbx(t, "cards", "create", "--name", "x", "--sql", "SELECT 1", "--database", "2", "--dry-run", "--url", srv.URL, "--api-key", "k")
	if err != nil {
		t.Fatalf("cards create --dry-run: %v", err)
	}
	if lines := envelopeLines(stderr); len(lines) != 0 {
		t.Errorf("--dry-run must not emit an envelope: %q", lines)
	}
}

// TestBuildErrorEnvelope_Classification covers the envelope builder's
// dispatch, including through wrap chains.
func TestBuildErrorEnvelope_Classification(t *testing.T) {
	qe := &queryError{Kind: "unknown_column", Message: "Unknown column 'stato'", Table: "ordini", Column: "stato", Hint: "use state", DB: 2}
	cases := []struct {
		name string
		err  error
		want errorEnvelope
	}{
		{"query error", qe,
			errorEnvelope{Kind: "unknown_column", Message: "Unknown column 'stato'", Table: "ordini", Column: "stato", Hint: "use state", DB: 2}},
		{"wrapped query error", fmt.Errorf("outer: %w", qe),
			errorEnvelope{Kind: "unknown_column", Message: "Unknown column 'stato'", Table: "ordini", Column: "stato", Hint: "use state", DB: 2}},
		{"write_locked", fmt.Errorf("gate: %w", &cierrors.APIError{Kind: "write_locked", Detail: "POST /api/card requires confirmation", Hint: "re-run with --yes"}),
			errorEnvelope{Kind: "write_locked", Message: "POST /api/card requires confirmation", Hint: "re-run with --yes"}},
		{"api error with db", withDB(fmt.Errorf("max retries exceeded: %w", &client.APIError{StatusCode: 404, Method: "POST", URL: "http://x/api/dataset"}), 7),
			errorEnvelope{Kind: "not_found", Message: "max retries exceeded: POST http://x/api/dataset: 404 ", DB: 7}},
		{"api error with hint", withHint(&client.APIError{StatusCode: 500, Method: "POST", URL: "http://x/q"}, "db down"),
			errorEnvelope{Kind: "server_error", Message: "POST http://x/q: 500  (db down)", Hint: "db down"}},
		{"validation", fmt.Errorf("ctx: %w", &validationError{msg: "invalid id"}),
			errorEnvelope{Kind: "validation", Message: "ctx: invalid id"}},
		{"config", &config.NoCredentialsError{},
			errorEnvelope{Kind: "auth_missing", Message: (&config.NoCredentialsError{}).Error()}},
		{"untyped", errors.New("boom"),
			errorEnvelope{Kind: "client_error", Message: "boom"}},
	}
	for _, tc := range cases {
		if got := buildErrorEnvelope(tc.err); got != tc.want {
			t.Errorf("%s:\n got  %+v\n want %+v", tc.name, got, tc.want)
		}
	}
}

// TestBuildErrorEnvelope_SandboxHint pins the sandbox hint: in agent mode, a
// network-class *client.APIError against a non-local host carries a hint
// naming dangerouslyDisableSandbox and that host — whichever host it is,
// taken from the failed request's URL. A local host gets none (it is never
// behind a sandbox allowlist), and outside agent mode nothing does (there is
// no sandbox to blame). Exercised as a unit test because the real failure
// depends on the caller's sandbox.
func TestBuildErrorEnvelope_SandboxHint(t *testing.T) {
	dialErr := func(url string) error {
		return fmt.Errorf("max retries exceeded: %w", &client.APIError{
			Method: "POST",
			URL:    url,
			Cause:  &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
		})
	}

	setAgentMode(t, true)
	for _, host := range []string{"metabase.example.com", "bi.internal.example.org"} {
		env := buildErrorEnvelope(withDB(dialErr("https://"+host+"/api/dataset"), 2))
		if env.Kind != "network" {
			t.Fatalf("kind = %q, want network", env.Kind)
		}
		if !strings.Contains(env.Hint, "dangerouslyDisableSandbox") || !strings.Contains(env.Hint, host) {
			t.Errorf("expected the hint to name dangerouslyDisableSandbox and %s, got: %q", host, env.Hint)
		}
		if env.DB != 2 {
			t.Errorf("db = %d, want 2", env.DB)
		}
	}
	// The hint names the host only — not the port, path or scheme.
	if env := buildErrorEnvelope(dialErr("https://Metabase.Example.com:8443/api/dataset")); !strings.Contains(env.Hint, "reaching metabase.example.com —") {
		t.Errorf("expected the bare lower-cased host in the hint, got: %q", env.Hint)
	}

	for _, local := range []string{"https://localhost:9/api/dataset", "http://127.0.0.1:3000/api/dataset", "http://[::1]:3000/api/dataset", "http://LOCALHOST/api/dataset"} {
		env := buildErrorEnvelope(dialErr(local))
		if env.Kind != "network" {
			t.Fatalf("%s: kind = %q, want network", local, env.Kind)
		}
		if env.Hint != "" {
			t.Errorf("%s: expected no sandbox hint for a local host, got: %q", local, env.Hint)
		}
	}

	// A non-network failure against the same host is not a sandbox problem.
	if env := buildErrorEnvelope(&client.APIError{StatusCode: 500, Method: "POST", URL: "https://metabase.example.com/api/dataset"}); env.Hint != "" {
		t.Errorf("expected no sandbox hint for a server error, got: %q", env.Hint)
	}

	setAgentMode(t, false)
	env := buildErrorEnvelope(dialErr("https://metabase.example.com/api/dataset"))
	if env.Kind != "network" {
		t.Fatalf("kind = %q, want network", env.Kind)
	}
	if env.Hint != "" {
		t.Errorf("expected no sandbox hint outside agent mode, got: %q", env.Hint)
	}
}

// TestNetworkFailureHint covers the helper directly, including input it
// cannot make sense of.
func TestNetworkFailureHint(t *testing.T) {
	setAgentMode(t, true)
	for _, raw := range []string{"", "://bad", "/api/health", "http://localhost:3000"} {
		if got := networkFailureHint(raw); got != "" {
			t.Errorf("networkFailureHint(%q) = %q, want none", raw, got)
		}
	}
	if got := networkFailureHint("https://metabase.example.com"); !strings.Contains(got, "metabase.example.com") {
		t.Errorf("expected a hint naming the host, got %q", got)
	}
	t.Setenv("MBX_AGENT_MODE", "")
	t.Setenv("CLAUDECODE", "1")
	if got := networkFailureHint("https://metabase.example.com"); got == "" {
		t.Error("CLAUDECODE=1 is agent mode too: expected a hint")
	}
}
