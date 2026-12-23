package commands

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/client"
	"github.com/nicolasacchi/mbx/internal/config"
)

// hijackAndReset forcibly resets the TCP connection for the current request
// (RST via SetLinger(0), not a graceful FIN) — the shape client.go's do()
// classifies as "network" (a *net.OpError), unlike a plain closed connection
// which surfaces as an unclassified io.EOF. Used to simulate a network-class
// failure for exactly ONE endpoint on an otherwise-healthy httptest server,
// where dial-refused/DNS tricks can't be scoped to a single path.
func hijackAndReset(w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		return
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = conn.Close()
}

// isolateConfigEnv points config resolution at a throwaway dir and clears
// ambient METABASE_*/flag state so a developer's real config/shell can't
// leak into a test. Mirrors internal/config's unexported isolate() helper —
// commands-package tests need their own copy since it's not exported.
func isolateConfigEnv(t *testing.T) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)
	t.Setenv(config.EnvURL, "")
	t.Setenv(config.EnvAPIKey, "")
	t.Setenv(config.EnvWriteAPIKey, "")
	t.Setenv(config.EnvDefaultDB, "")

	origURL, origKey, origProject := urlFlag, apiKeyFlag, projectFlag
	urlFlag, apiKeyFlag, projectFlag = "", "", ""
	t.Cleanup(func() { urlFlag, apiKeyFlag, projectFlag = origURL, origKey, origProject })
}

func captureConfigStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	fn()
	w.Close()
	os.Stdout = orig
	out, _ := io.ReadAll(r)
	return string(out)
}

// TestAddProjectToConfig_RoundTrip: Only the first project becomes the default.
func TestAddProjectToConfig_RoundTrip(t *testing.T) {
	isolateConfigEnv(t)

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg == nil {
		cfg = &config.Config{}
	}
	isFirst, replaced := addProjectToConfig(cfg, "staging", config.Project{
		URL:    "https://metabase-staging.example.com",
		APIKey: "mb_staging",
	})
	if !isFirst {
		t.Error("the first project added must report isFirst=true")
	}
	if replaced {
		t.Error("a brand-new project must not report replaced=true")
	}
	if cfg.DefaultProject != "staging" {
		t.Errorf("DefaultProject = %q, want staging (first project auto-defaults)", cfg.DefaultProject)
	}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}

	reloaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	proj, ok := reloaded.Projects["staging"]
	if !ok {
		t.Fatal("project 'staging' did not round-trip through Save/Load")
	}
	if proj.URL != "https://metabase-staging.example.com" || proj.APIKey != "mb_staging" {
		t.Errorf("round-tripped project = %+v", proj)
	}

	// A second, differently-named project must NOT steal the default.
	isFirstSecond, replacedSecond := addProjectToConfig(reloaded, "prod2", config.Project{URL: "https://x", APIKey: "k"})
	if isFirstSecond {
		t.Error("the second project added must report isFirst=false")
	}
	if replacedSecond {
		t.Error("a brand-new second project must not report replaced=true")
	}
	if reloaded.DefaultProject != "staging" {
		t.Errorf("DefaultProject changed to %q on second add, want staging preserved", reloaded.DefaultProject)
	}
}

// TestAddProjectToConfig_ReplacesExisting: The caller must be able to say
// "replaced" instead of "added".
func TestAddProjectToConfig_ReplacesExisting(t *testing.T) {
	cfg := &config.Config{}

	_, replaced := addProjectToConfig(cfg, "staging", config.Project{URL: "https://old.example.com", APIKey: "old-key"})
	if replaced {
		t.Fatal("the first add of 'staging' must not report replaced=true")
	}

	_, replaced = addProjectToConfig(cfg, "staging", config.Project{URL: "https://new.example.com", APIKey: "new-key"})
	if !replaced {
		t.Error("re-adding an existing project name must report replaced=true")
	}
	if got := cfg.Projects["staging"]; got.URL != "https://new.example.com" || got.APIKey != "new-key" {
		t.Errorf("the second add must overwrite the entry, got %+v", got)
	}
}

func TestValidateConfigURLScheme(t *testing.T) {
	cases := []struct {
		url     string
		wantErr bool
	}{
		{"https://metabase.example.com", false},
		{"http://localhost:3000", false},
		{"http://LOCALHOST:3000", false}, // hostname compare must be case-insensitive
		{"http://127.0.0.1:3000", false},
		{"http://metabase.example.com", true}, // http on a non-local host — SEC-001
		{"ftp://metabase.example.com", true},
		{"metabase.example.com", true}, // no scheme at all
	}
	for _, tc := range cases {
		err := validateConfigURLScheme(tc.url)
		if (err != nil) != tc.wantErr {
			t.Errorf("validateConfigURLScheme(%q) err=%v, wantErr=%v", tc.url, err, tc.wantErr)
		}
	}
}

// TestValidateConfigURLScheme_ExitCodeMatchesLoadCredentials: `config add` and
// LoadCredentials must give the same exit code for the same bad URL.
func TestValidateConfigURLScheme_ExitCodeMatchesLoadCredentials(t *testing.T) {
	err := validateConfigURLScheme("ftp://metabase.example")
	if err == nil {
		t.Fatal("expected an error for a non-https/non-local scheme")
	}
	ec, ok := err.(interface{ ExitCode() int })
	if !ok {
		t.Fatalf("validateConfigURLScheme's error is not typed with ExitCode(): %T", err)
	}
	if ec.ExitCode() != 3 {
		t.Errorf("ExitCode() = %d, want 3 (same as LoadCredentials's equivalent rejection)", ec.ExitCode())
	}
	if kindOf(err, "") != "validation" {
		t.Errorf("expected kind=validation, got %v", err)
	}
}

// TestRunConfigDoctor_JSONAuthMissing: Missing credentials give one JSON object
// on stdout and exit code 2.
func TestRunConfigDoctor_JSONAuthMissing(t *testing.T) {
	isolateConfigEnv(t)

	var runErr error
	stdout := captureConfigStdout(t, func() {
		runErr = runConfigDoctor(true, false)
	})

	if runErr == nil {
		t.Fatal("expected an error for missing credentials")
	}
	ec, ok := runErr.(interface{ ExitCode() int })
	if !ok || ec.ExitCode() != 2 {
		t.Errorf("expected a typed error with ExitCode()==2, got %v (%T)", runErr, runErr)
	}

	if gjson.Get(stdout, "kind").String() != "auth_missing" {
		t.Errorf("expected kind=auth_missing in JSON output, got: %s", stdout)
	}
	if gjson.Get(stdout, "ok").Bool() {
		t.Errorf("expected ok=false in JSON output, got: %s", stdout)
	}
	if gjson.Get(stdout, "remediation").String() == "" {
		t.Errorf("expected a non-empty remediation, got: %s", stdout)
	}
}

// TestRunConfigDoctor_JSONGenericGetClientErrorStillEmitsJSON: Any getClient()
// failure prints exactly one JSON object.
func TestRunConfigDoctor_JSONGenericGetClientErrorStillEmitsJSON(t *testing.T) {
	isolateConfigEnv(t)
	// LoadCredentials only validates --project against a config file that
	// exists — with no file at all it's a silent no-op — so write one with
	// a DIFFERENT project to actually exercise the unknown-project branch.
	if err := config.Save(&config.Config{Projects: map[string]config.Project{"other": {URL: "https://x", APIKey: "k"}}}); err != nil {
		t.Fatal(err)
	}
	origProject := projectFlag
	projectFlag = "does-not-exist"
	t.Cleanup(func() { projectFlag = origProject })

	var runErr error
	stdout := captureConfigStdout(t, func() {
		runErr = runConfigDoctor(true, false)
	})

	if runErr == nil {
		t.Fatal("expected an error for an unknown --project")
	}
	if !gjson.Valid(stdout) {
		t.Fatalf("expected exactly one valid JSON object on stdout, got: %q", stdout)
	}
	if gjson.Get(stdout, "ok").Bool() {
		t.Errorf("expected ok=false, got: %s", stdout)
	}
	if !strings.Contains(gjson.Get(stdout, "message").String(), "not found") {
		t.Errorf("expected the unknown-project message, got: %s", stdout)
	}
	if gjson.Get(stdout, "kind").String() == "" {
		t.Errorf("expected a non-empty kind, got: %s", stdout)
	}
}

// TestRunConfigDoctor_RequireGatesOnPermissionProbe: A failed permission probe
// is advisory without --require and fatal with it.
func TestRunConfigDoctor_RequireGatesOnPermissionProbe(t *testing.T) {
	isolateConfigEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/user/current":
			_, _ = w.Write([]byte(`{"id":1,"email":"x@example.com"}`))
		case "/api/permissions/group":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"forbidden"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	urlFlag, apiKeyFlag = srv.URL, "test-key"

	// Without --require: a permission-probe failure is advisory, doctor succeeds.
	_ = captureConfigStdout(t, func() {
		if err := runConfigDoctor(true, false); err != nil {
			t.Errorf("without --require, a permission-probe failure must not be fatal: %v", err)
		}
	})

	// With --require: the same failure becomes fatal with the typed exit code.
	var requireErr error
	requireOut := captureConfigStdout(t, func() {
		requireErr = runConfigDoctor(true, true)
	})
	if requireErr == nil {
		t.Fatal("expected --require to fail on a permission-probe error")
	}
	var apiErr *client.APIError
	if !errors.As(requireErr, &apiErr) {
		t.Fatalf("expected *client.APIError, got %T: %v", requireErr, requireErr)
	}
	if apiErr.ExitCode() != 2 {
		t.Errorf("ExitCode() = %d, want 2", apiErr.ExitCode())
	}
	if gjson.Get(requireOut, "ok").Bool() {
		t.Errorf("expected ok=false with --require, got: %s", requireOut)
	}
}

// TestRunConfigDoctor_RequireGatesOnPermissionProbe_NetworkFailure: A network
// failure of the probe must be reported as such, not as a missing permission.
func TestRunConfigDoctor_RequireGatesOnPermissionProbe_NetworkFailure(t *testing.T) {
	isolateConfigEnv(t)
	// A reset connection is retried; keep the waits short.
	defer client.SetRetryTuningForTests(1, time.Millisecond)()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/health":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/api/user/current":
			_, _ = w.Write([]byte(`{"id":1,"email":"x@example.com"}`))
		case "/api/permissions/group":
			hijackAndReset(w) // network-class failure, NOT a 403
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	urlFlag, apiKeyFlag = srv.URL, "test-key"

	var requireErr error
	requireOut := captureConfigStdout(t, func() {
		requireErr = runConfigDoctor(true, true)
	})
	if requireErr == nil {
		t.Fatal("expected --require to fail on a network-class permission-probe error")
	}
	var apiErr *client.APIError
	if !errors.As(requireErr, &apiErr) {
		t.Fatalf("expected *client.APIError, got %T: %v", requireErr, requireErr)
	}
	if apiErr.StatusCode != 0 {
		t.Errorf("StatusCode = %d, want 0 (the REAL transport error, not a 403)", apiErr.StatusCode)
	}
	if apiErr.ExitCode() != 1 {
		t.Errorf("ExitCode() = %d, want 1 (network-class failures don't get the auth exit code)", apiErr.ExitCode())
	}
	if gjson.Get(requireOut, "kind").String() != "network" {
		t.Errorf("expected kind=network, got: %s", requireOut)
	}
	if gjson.Get(requireOut, "kind").String() == "not_authorized" {
		t.Error("a connectivity blip must not be misreported as not_authorized")
	}
}

// TestRunConfigDoctor_HealthProbeUnreachable: An unreachable /api/health is a
// network problem, not a bad key.
func TestRunConfigDoctor_HealthProbeUnreachable(t *testing.T) {
	isolateConfigEnv(t)
	// Keep the waits between the attempts short.
	defer client.SetRetryTuningForTests(1, time.Millisecond)()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := srv.URL
	srv.Close() // nothing listens here anymore -> connection refused
	urlFlag, apiKeyFlag = deadURL, "test-key"

	var runErr error
	stdout := captureConfigStdout(t, func() {
		runErr = runConfigDoctor(true, false)
	})

	if runErr == nil {
		t.Fatal("expected an error when /api/health is unreachable")
	}
	var apiErr *client.APIError
	if !errors.As(runErr, &apiErr) {
		t.Fatalf("expected *client.APIError, got %T: %v", runErr, runErr)
	}
	if apiErr.ExitCode() != 1 {
		t.Errorf("ExitCode() = %d, want 1", apiErr.ExitCode())
	}
	if gjson.Get(stdout, "kind").String() != "network" {
		t.Errorf("expected kind=network, got: %s", stdout)
	}
	if gjson.Get(stdout, "ok").Bool() {
		t.Errorf("expected ok=false, got: %s", stdout)
	}
	if gjson.Get(stdout, "remediation").String() == "" {
		t.Errorf("expected a non-empty remediation, got: %s", stdout)
	}
}
