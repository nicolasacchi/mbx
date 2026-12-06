package commands

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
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
	t.Setenv(config.EnvAuditDB, "")

	origURL, origKey, origProject := urlFlag, apiKeyFlag, projectFlag
	urlFlag, apiKeyFlag, projectFlag = "", "", ""
	t.Cleanup(func() { urlFlag, apiKeyFlag, projectFlag = origURL, origKey, origProject })
	resetCredentialNotes(t)
}

// resetCredentialNotes clears printCredentialNotes's once-per-process memory
// so a test sees the notes its own getClient() call produces.
func resetCredentialNotes(t *testing.T) {
	t.Helper()
	clearNotes := func() {
		credentialNotes.Lock()
		credentialNotes.seen = nil
		credentialNotes.Unlock()
	}
	clearNotes()
	t.Cleanup(clearNotes)
}

// writeRawConfig writes raw TOML to the (isolated) config path — raw so tests
// can produce files config.Save never would, such as malformed TOML.
func writeRawConfig(t *testing.T, content string) {
	t.Helper()
	path, err := config.Path()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// setConfigAddFlags sets `config add`'s flag vars (and the global --dry-run)
// for one RunE call and restores them afterwards.
func setConfigAddFlags(t *testing.T, url, key, writeKey string, defaultDB int, dryRun bool) {
	t.Helper()
	origURL, origKey, origWrite, origDB, origDry := configAddURLFlag, configAddAPIKeyFlag, configAddWriteAPIKeyFlag, configAddDefaultDBFlag, dryRunFlag
	configAddURLFlag, configAddAPIKeyFlag, configAddWriteAPIKeyFlag, configAddDefaultDBFlag, dryRunFlag = url, key, writeKey, defaultDB, dryRun
	t.Cleanup(func() {
		configAddURLFlag, configAddAPIKeyFlag, configAddWriteAPIKeyFlag, configAddDefaultDBFlag, dryRunFlag = origURL, origKey, origWrite, origDB, origDry
	})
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

// TestAddProjectToConfig_RoundTrip pins W6's `config add` core: writing via
// the already-atomic Save/Load, and the "first project becomes default"
// rule (only the first — a second add must not steal the default).
func TestAddProjectToConfig_RoundTrip(t *testing.T) {
	isolateConfigEnv(t)

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg == nil {
		cfg = &config.Config{}
	}
	isFirst, replaced, _ := addProjectToConfig(cfg, "staging", config.Project{
		URL:    "https://metabase-staging.example.com",
		APIKey: "mb_staging",
	}, projectFlagsGiven{})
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
	isFirstSecond, replacedSecond, _ := addProjectToConfig(reloaded, "prod2", config.Project{URL: "https://x", APIKey: "k"}, projectFlagsGiven{})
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

// TestAddProjectToConfig_ReplacesExisting pins the review fix: re-adding an
// already-present project name used to silently overwrite it while still
// reporting "added" — the caller must be able to tell replaced from added
// so it can print an honest message.
func TestAddProjectToConfig_ReplacesExisting(t *testing.T) {
	cfg := &config.Config{}

	_, replaced, kept := addProjectToConfig(cfg, "staging", config.Project{URL: "https://old.example.com", APIKey: "old-key"}, projectFlagsGiven{})
	if replaced {
		t.Fatal("the first add of 'staging' must not report replaced=true")
	}
	if len(kept) != 0 {
		t.Errorf("a brand-new project keeps nothing, got %v", kept)
	}

	_, replaced, kept = addProjectToConfig(cfg, "staging", config.Project{URL: "https://new.example.com", APIKey: "new-key"}, projectFlagsGiven{})
	if !replaced {
		t.Error("re-adding an existing project name must report replaced=true")
	}
	if got := cfg.Projects["staging"]; got.URL != "https://new.example.com" || got.APIKey != "new-key" {
		t.Errorf("the second add must overwrite the entry, got %+v", got)
	}
	if len(kept) != 0 {
		t.Errorf("the existing project had no write key / default_db to keep, got %v", kept)
	}
}

// TestAddProjectToConfig_ReplaceKeepsWhatWasNotGiven pins the merge rule for
// re-adding a project: url and api_key are always replaced; write_api_key and
// default_db only when their flag was passed. Re-adding to rotate a key used
// to reset default_db to 0 (queries silently moved to the built-in DB 2) and
// drop the write key (writes went out with the read key).
func TestAddProjectToConfig_ReplaceKeepsWhatWasNotGiven(t *testing.T) {
	existing := config.Project{URL: "https://old.example", APIKey: "old-key", WriteAPIKey: "old-write", DefaultDB: 4}
	cases := []struct {
		name      string
		proj      config.Project
		given     projectFlagsGiven
		wantWrite string
		wantDB    int
		wantKept  []string
	}{
		{"neither flag: both kept",
			config.Project{URL: "https://new.example", APIKey: "new-key"}, projectFlagsGiven{},
			"old-write", 4, []string{"write_api_key", "default_db"}},
		{"--write-api-key only: default_db kept",
			config.Project{URL: "https://new.example", APIKey: "new-key", WriteAPIKey: "new-write"}, projectFlagsGiven{WriteAPIKey: true},
			"new-write", 4, []string{"default_db"}},
		{"--default-db only: write key kept",
			config.Project{URL: "https://new.example", APIKey: "new-key", DefaultDB: 9}, projectFlagsGiven{DefaultDB: true},
			"old-write", 9, []string{"write_api_key"}},
		{"both flags: both replaced",
			config.Project{URL: "https://new.example", APIKey: "new-key", WriteAPIKey: "new-write", DefaultDB: 9}, projectFlagsGiven{WriteAPIKey: true, DefaultDB: true},
			"new-write", 9, nil},
		{"both flags given empty: both cleared",
			config.Project{URL: "https://new.example", APIKey: "new-key"}, projectFlagsGiven{WriteAPIKey: true, DefaultDB: true},
			"", 0, nil},
	}
	for _, tc := range cases {
		cfg := &config.Config{DefaultProject: "p1", Projects: map[string]config.Project{"p1": existing}}
		isFirst, replaced, kept := addProjectToConfig(cfg, "p1", tc.proj, tc.given)
		if isFirst || !replaced {
			t.Errorf("%s: isFirst=%v replaced=%v, want false/true", tc.name, isFirst, replaced)
		}
		got := cfg.Projects["p1"]
		if got.URL != "https://new.example" || got.APIKey != "new-key" {
			t.Errorf("%s: url/api_key must always be replaced, got %+v", tc.name, got)
		}
		if got.WriteAPIKey != tc.wantWrite || got.DefaultDB != tc.wantDB {
			t.Errorf("%s: write_api_key=%q default_db=%d, want %q / %d", tc.name, got.WriteAPIKey, got.DefaultDB, tc.wantWrite, tc.wantDB)
		}
		if !reflect.DeepEqual(kept, tc.wantKept) {
			t.Errorf("%s: kept = %v, want %v", tc.name, kept, tc.wantKept)
		}
	}
}

// TestConfigAdd_ReplaceEndToEnd drives `mbx config add` on an existing project
// through the real flag parsing (the merge depends on which flags were
// actually passed): rotating the key keeps default_db and the write key, the
// --dry-run preview shows what would really be written, and passing the flags
// replaces — or clears — them.
func TestConfigAdd_ReplaceEndToEnd(t *testing.T) {
	isolateConfigEnv(t)
	const seeded = `default_project = "p1"

[projects.p1]
url = "https://old.example"
api_key = "old-key-0123456789"
write_api_key = "old-write-0123456789"
default_db = 4
`
	writeRawConfig(t, seeded)
	path, _ := config.Path()
	load := func() config.Project {
		t.Helper()
		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Projects["p1"]
	}

	// --dry-run: the preview is the merged project, and nothing is written.
	stdout, stderr, err := executeMbx(t, "config", "add", "p1", "--url", "https://new.example", "--api-key", "new-key-0123456789", "--dry-run")
	if err != nil {
		t.Fatalf("config add --dry-run: %v\n%s", err, stderr)
	}
	if got := gjson.Get(stdout, "default_db").Int(); got != 4 {
		t.Errorf("preview default_db = %d, want the kept 4:\n%s", got, stdout)
	}
	if got := gjson.Get(stdout, "write_api_key").String(); got != redact("old-write-0123456789") {
		t.Errorf("preview write_api_key = %q, want the kept key, redacted:\n%s", got, stdout)
	}
	if got := gjson.Get(stdout, "kept").Raw; got == "" || !strings.Contains(got, "write_api_key") || !strings.Contains(got, "default_db") {
		t.Errorf("preview should list the kept fields, got %q:\n%s", got, stdout)
	}
	if got := gjson.Get(stdout, "url").String(); got != "https://new.example" {
		t.Errorf("preview url = %q", got)
	}
	if strings.Contains(stdout+stderr, "old-write-0123456789") || strings.Contains(stdout+stderr, "new-key-0123456789") {
		t.Errorf("the preview must redact keys:\n%s\n%s", stdout, stderr)
	}
	if after, _ := os.ReadFile(path); string(after) != seeded {
		t.Errorf("--dry-run modified the config file:\n%s", after)
	}

	// Rotate the key: url + api_key replaced, the rest kept, and said so.
	_, stderr, err = executeMbx(t, "config", "add", "p1", "--url", "https://new.example", "--api-key", "new-key-0123456789")
	if err != nil {
		t.Fatalf("config add: %v\n%s", err, stderr)
	}
	if got := load(); got.URL != "https://new.example" || got.APIKey != "new-key-0123456789" ||
		got.WriteAPIKey != "old-write-0123456789" || got.DefaultDB != 4 {
		t.Errorf("re-adding without --write-api-key/--default-db must keep them, got %+v", got)
	}
	if !strings.Contains(stderr, "replaced") || !strings.Contains(stderr, "kept its write_api_key and default_db") {
		t.Errorf("expected a message naming what was kept, got %q", stderr)
	}

	// Passing the flags replaces them.
	_, stderr, err = executeMbx(t, "config", "add", "p1", "--url", "https://new.example", "--api-key", "new-key-0123456789",
		"--write-api-key", "new-write-0123456789", "--default-db", "9")
	if err != nil {
		t.Fatalf("config add: %v\n%s", err, stderr)
	}
	if got := load(); got.WriteAPIKey != "new-write-0123456789" || got.DefaultDB != 9 {
		t.Errorf("explicit --write-api-key/--default-db must replace, got %+v", got)
	}
	if strings.Contains(stderr, "kept") {
		t.Errorf("nothing was kept, but the message says so: %q", stderr)
	}

	// ...and passing them empty clears them — the only way to do so.
	if _, stderr, err = executeMbx(t, "config", "add", "p1", "--url", "https://new.example", "--api-key", "new-key-0123456789",
		"--write-api-key", "", "--default-db", "0"); err != nil {
		t.Fatalf("config add: %v\n%s", err, stderr)
	}
	if got := load(); got.WriteAPIKey != "" || got.DefaultDB != 0 {
		t.Errorf("explicit empty --write-api-key / --default-db 0 must clear, got %+v", got)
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

// TestValidateConfigURLScheme_ExitCodeMatchesLoadCredentials is a live-smoke-
// caught regression test: `config add`'s scheme check (this file, via
// validateConfigURLScheme) and LoadCredentials's scheme check (config
// package) enforce the identical rule but used to return DIFFERENT error
// shapes — validateConfigURLScheme returned a plain fmt.Errorf (exit 1),
// LoadCredentials wrapped the same failure in a typed
// *config.InvalidURLSchemeError (exit 3) — so `mbx config add x --url
// ftp://...` and a `METABASE_URL=ftp://...` env var hitting the same
// violation exited with DIFFERENT codes for the same mistake. Both now
// delegate to config.ValidateURLScheme, which returns the typed error
// itself, so both paths agree.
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

// TestRunConfigDoctor_JSONAuthMissing pins the doctor --json golden path:
// unset credentials must yield a single JSON object on stdout with
// kind:"auth_missing" and ok:false, plus a typed error whose ExitCode()==2
// (the fleet auth exit code) rather than the generic 1 the bare
// ErrNoCredentials sentinel used to produce.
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

// TestRunConfigDoctor_JSONGenericGetClientErrorStillEmitsJSON pins the
// review fix: ANY getClient() failure — not just the missing-credentials
// one — must still emit exactly one JSON object to stdout. Before the fix,
// an unknown --project (or a malformed --timeout) hit a bare `return err`
// with nothing printed, breaking the "config doctor --json always emits
// one JSON object" contract downstream scripts rely on.
func TestRunConfigDoctor_JSONGenericGetClientErrorStillEmitsJSON(t *testing.T) {
	isolateConfigEnv(t)
	// Write a config with a DIFFERENT project to exercise the unknown-project
	// branch (no config file at all is its own error, covered below).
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
	if gjson.Get(stdout, "kind").String() != "config_error" {
		t.Errorf("expected kind=config_error, got: %s", stdout)
	}
	if ec, ok := runErr.(interface{ ExitCode() int }); !ok || ec.ExitCode() != 3 {
		t.Errorf("expected a typed error with ExitCode()==3, got %v (%T)", runErr, runErr)
	}
}

// TestRunConfigDoctor_ConfigErrors pins doctor's report for the typed config
// errors: one JSON object, kind "config_error" (never the misleading
// "auth_missing"), exit code 3, and a remediation that fits the cause.
func TestRunConfigDoctor_ConfigErrors(t *testing.T) {
	const prod = "default_project = \"production\"\n[projects.production]\nurl = \"https://prod.example\"\napi_key = \"prod-key-0123456789\"\n"
	cases := []struct {
		name        string
		config      string // "" = no config file
		env         map[string]string
		project     string
		wantMessage string
		wantRemedy  string
	}{
		{name: "malformed TOML, even with env credentials", config: "default_project = \n[projects",
			env:         map[string]string{config.EnvURL: "https://env.example", config.EnvAPIKey: "env-key"},
			wantMessage: "not valid TOML", wantRemedy: "fix the config file"},
		{name: "--project with no config file", project: "staging",
			env:         map[string]string{config.EnvURL: "https://env.example", config.EnvAPIKey: "env-key"},
			wantMessage: "no config file", wantRemedy: "mbx config add"},
		{name: "project key would go to the env URL", config: prod,
			env:         map[string]string{config.EnvURL: "https://other.example"},
			wantMessage: "refusing to send the API key", wantRemedy: "--project"},
		{name: "invalid MBX_DEFAULT_DB", config: prod,
			env:         map[string]string{config.EnvDefaultDB: "2abc"},
			wantMessage: "MBX_DEFAULT_DB", wantRemedy: "positive integer"},
		{name: "invalid profile", config: prod + "[projects.production.db_aliases.prod]\nname = \"(\"\n",
			wantMessage: "db_aliases.prod", wantRemedy: "fix the config file"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateConfigEnv(t)
			if tc.config != "" {
				writeRawConfig(t, tc.config)
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			projectFlag = tc.project

			var runErr error
			stdout := captureConfigStdout(t, func() {
				runErr = runConfigDoctor(true, false)
			})

			if runErr == nil {
				t.Fatal("expected an error")
			}
			var ec interface{ ExitCode() int }
			if !errors.As(runErr, &ec) || ec.ExitCode() != 3 {
				t.Errorf("expected ExitCode()==3, got %v (%T)", runErr, runErr)
			}
			if !gjson.Valid(stdout) {
				t.Fatalf("expected exactly one valid JSON object on stdout, got: %q", stdout)
			}
			if got := gjson.Get(stdout, "kind").String(); got != "config_error" {
				t.Errorf("kind = %q, want config_error: %s", got, stdout)
			}
			if gjson.Get(stdout, "ok").Bool() {
				t.Errorf("expected ok=false, got: %s", stdout)
			}
			if !strings.Contains(gjson.Get(stdout, "message").String(), tc.wantMessage) {
				t.Errorf("message should mention %q, got: %s", tc.wantMessage, stdout)
			}
			if !strings.Contains(gjson.Get(stdout, "remediation").String(), tc.wantRemedy) {
				t.Errorf("remediation should mention %q, got: %s", tc.wantRemedy, stdout)
			}
			if strings.Contains(stdout, "prod-key-0123456789") {
				t.Errorf("doctor output leaks the API key: %s", stdout)
			}
		})
	}
}

// TestGetClient_PrintsCredentialNotesOnce pins the stderr side of
// Credentials.Warnings: getClient prints each as "note: ...", and only once
// per process even though it runs twice per invocation (prewarm + command).
func TestGetClient_PrintsCredentialNotesOnce(t *testing.T) {
	isolateConfigEnv(t)
	writeRawConfig(t, "default_project = \"production\"\n"+
		"[projects.production]\nurl = \"https://prod.example\"\napi_key = \"prod-key\"\n"+
		"[projects.staging]\nurl = \"https://staging.example\"\napi_key = \"staging-key\"\n")
	t.Setenv(config.EnvURL, "https://env.example")
	t.Setenv(config.EnvAPIKey, "env-key-0123456789")
	projectFlag = "staging"

	var creds *config.Credentials
	stderr := captureStderr(t, func() {
		for i := 0; i < 2; i++ {
			var err error
			if _, creds, err = getClient(); err != nil {
				t.Fatalf("getClient: %v", err)
			}
		}
	})

	if creds.URL != "https://staging.example" || creds.APIKey != "staging-key" {
		t.Errorf("--project staging must win over the environment, got url=%q", creds.URL)
	}
	want := "note: --project staging overrides METABASE_URL, METABASE_API_KEY from the environment\n"
	if stderr != want {
		t.Errorf("stderr = %q, want exactly one %q", stderr, want)
	}
	if strings.Contains(stderr, "env-key-0123456789") || strings.Contains(stderr, "staging-key") {
		t.Errorf("a note leaked key material: %q", stderr)
	}
}

// TestConfigShow_ReportsSources pins `config show`: where the URL and key
// came from and which project is selected, with keys still redacted.
func TestConfigShow_ReportsSources(t *testing.T) {
	isolateConfigEnv(t)
	writeRawConfig(t, "default_project = \"production\"\n"+
		"[projects.production]\nurl = \"https://prod.example\"\napi_key = \"prod-key-0123456789\"\n"+
		"write_api_key = \"prod-write-0123456789\"\ndefault_db = 4\naudit_db = 69\n"+
		"[projects.production.db_aliases.prod]\nengine = \"mysql\"\n")
	t.Setenv(config.EnvAPIKey, "env-key-0123456789")

	var runErr error
	stdout := captureConfigStdout(t, func() {
		runErr = configShowCmd.RunE(configShowCmd, nil)
	})
	if runErr != nil {
		t.Fatalf("config show: %v", runErr)
	}
	for path, want := range map[string]string{
		"url":                  "https://prod.example",
		"url_source":           "project:production",
		"api_key_source":       "env",
		"write_api_key_source": "project:production",
		"project":              "production",
		"default_db":           "4",
		"profile.audit_db":     "69",
		"profile.db_aliases.0": "prod",
	} {
		if got := gjson.Get(stdout, path).String(); got != want {
			t.Errorf("%s = %q, want %q\n%s", path, got, want, stdout)
		}
	}
	for _, secret := range []string{"env-key-0123456789", "prod-key-0123456789", "prod-write-0123456789"} {
		if strings.Contains(stdout, secret) {
			t.Errorf("config show leaks %q:\n%s", secret, stdout)
		}
	}

	// An explicit --project that overrides the environment reports the note.
	projectFlag = "production"
	stdout = captureConfigStdout(t, func() {
		runErr = configShowCmd.RunE(configShowCmd, nil)
	})
	if runErr != nil {
		t.Fatalf("config show --project: %v", runErr)
	}
	if got := gjson.Get(stdout, "api_key_source").String(); got != "project:production" {
		t.Errorf("api_key_source = %q, want project:production", got)
	}
	if !strings.Contains(gjson.Get(stdout, "warnings.0").String(), "overrides METABASE_API_KEY") {
		t.Errorf("expected the override note in warnings, got:\n%s", stdout)
	}
}

// TestConfigAdd_DryRunWritesNothing pins the fix for `config add --dry-run`
// writing the file anyway: the preview names what would be written (keys
// redacted) and neither creates nor modifies the config file.
func TestConfigAdd_DryRunWritesNothing(t *testing.T) {
	isolateConfigEnv(t)
	path, _ := config.Path()

	run := func() string {
		t.Helper()
		var buf bytes.Buffer
		configAddCmd.SetOut(&buf)
		defer configAddCmd.SetOut(nil)
		_ = captureStderr(t, func() {
			if err := configAddCmd.RunE(configAddCmd, []string{"staging"}); err != nil {
				t.Fatalf("config add: %v", err)
			}
		})
		return buf.String()
	}

	// No config file yet: nothing may be created.
	setConfigAddFlags(t, "https://staging.example/", "staging-key-0123456789", "staging-write-0123456789", 7, true)
	out := run()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("--dry-run must not create %s (stat err=%v)", path, err)
	}
	for field, want := range map[string]string{
		"dry_run":     "true",
		"action":      "add",
		"project":     "staging",
		"url":         "https://staging.example",
		"default_db":  "7",
		"set_default": "true",
		"config_path": path,
	} {
		if got := gjson.Get(out, field).String(); got != want {
			t.Errorf("%s = %q, want %q\n%s", field, got, want, out)
		}
	}
	if strings.Contains(out, "staging-key-0123456789") || strings.Contains(out, "staging-write-0123456789") {
		t.Errorf("the preview must redact keys:\n%s", out)
	}
	if gjson.Get(out, "api_key").String() == "" || gjson.Get(out, "write_api_key").String() == "" {
		t.Errorf("the preview should still show (redacted) keys:\n%s", out)
	}

	// Existing project: the file must stay byte-for-byte the same.
	writeRawConfig(t, "default_project = \"staging\"\n[projects.staging]\nurl = \"https://old.example\"\napi_key = \"old-key\"\n")
	before, _ := os.ReadFile(path)
	out = run()
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Errorf("--dry-run modified the config file:\n%s", after)
	}
	if got := gjson.Get(out, "action").String(); got != "replace" {
		t.Errorf("action = %q, want replace", got)
	}
}

// TestConfigAdd_ReplaceKeepsProfile pins that re-adding an existing project
// only replaces what the invocation spells out — url and api_key here, since
// --write-api-key / --default-db are not passed (RunE is called directly, so
// neither flag is marked as changed): the hand-written instance profile
// (which `config add` has no flags for) used to be wiped with the rest of
// the block, and write_api_key / default_db used to be reset to "" / 0.
func TestConfigAdd_ReplaceKeepsProfile(t *testing.T) {
	isolateConfigEnv(t)
	writeRawConfig(t, `default_project = "production"

[projects.production]
url = "https://old.example"
api_key = "old-key"
write_api_key = "old-write"
default_db = 4
audit_db = 69

[projects.production.db_aliases.prod]
engine = "mysql"
name = "^production"

[[projects.production.gotchas]]
table = "ordini"
column = "stato"
hint = "use state"

[[projects.production.alias_seeds]]
alias = "funnel"
search = "Website Funnel Trend"

[projects.other]
url = "https://other.example"
api_key = "other-key"
audit_db = 12
`)
	before, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	setConfigAddFlags(t, "https://new.example", "new-key", "", 0, false)
	stderr := captureStderr(t, func() {
		if err := configAddCmd.RunE(configAddCmd, []string{"production"}); err != nil {
			t.Fatalf("config add: %v", err)
		}
	})
	if !strings.Contains(stderr, "replaced") {
		t.Errorf("expected a 'replaced' message, got %q", stderr)
	}

	after, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	got, old := after.Projects["production"], before.Projects["production"]
	if got.URL != "https://new.example" || got.APIKey != "new-key" {
		t.Errorf("url/api_key must be replaced by the new invocation, got %+v", got)
	}
	if got.WriteAPIKey != "old-write" || got.DefaultDB != 4 {
		t.Errorf("write_api_key/default_db must survive a re-add that does not pass their flags, got %+v", got)
	}
	if got.AuditDB != 69 || !reflect.DeepEqual(got.DBAliases, old.DBAliases) ||
		!reflect.DeepEqual(got.Gotchas, old.Gotchas) || !reflect.DeepEqual(got.AliasSeeds, old.AliasSeeds) {
		t.Errorf("the profile must survive a re-add:\n got %+v\nwant %+v", got, old)
	}
	if !reflect.DeepEqual(after.Projects["other"], before.Projects["other"]) {
		t.Errorf("an unrelated project changed: %+v", after.Projects["other"])
	}
	if after.DefaultProject != "production" {
		t.Errorf("DefaultProject = %q, want production", after.DefaultProject)
	}
}

// TestConfigAdd_ReportsMalformedConfig: `config add` refuses to overwrite a
// config file it cannot parse, with the same typed error everything else
// gets.
func TestConfigAdd_ReportsMalformedConfig(t *testing.T) {
	isolateConfigEnv(t)
	writeRawConfig(t, "default_project = \n[projects")
	path, _ := config.Path()
	before, _ := os.ReadFile(path)

	setConfigAddFlags(t, "https://new.example", "new-key", "", 0, false)
	err := configAddCmd.RunE(configAddCmd, []string{"production"})
	if kindOf(err, "") != "config_error" {
		t.Fatalf("expected a config_error, got %v", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Error("a malformed config file must be left untouched")
	}
}

// TestRunConfigDoctor_RequireGatesOnPermissionProbe pins --require's one new
// behavior: a permission-group-probe failure (403) is advisory without
// --require (doctor still exits 0) but fatal with it, via a typed
// *client.APIError so the exit code is the fleet-standard 2.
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

// TestRunConfigDoctor_RequireGatesOnPermissionProbe_NetworkFailure is the
// carried-finding-A regression test: before W7, a permission-group-probe
// failure that was NOT an *APIError (e.g. a raw transport error) fell
// through to a fabricated &client.APIError{StatusCode:403} — misreporting a
// connectivity blip as kind "not_authorized"/exit 2. Post-W7, client.go
// types transport failures as *APIError too, so the same probe failure must
// now surface honestly as kind "network"/exit 1 with the real error text.
func TestRunConfigDoctor_RequireGatesOnPermissionProbe_NetworkFailure(t *testing.T) {
	isolateConfigEnv(t)
	// hijackAndReset is a connection-RESET, which do() retries up to
	// maxRetries (same as connection-refused) before giving up — production
	// pays the full ~7.5s exponential backoff for that. Same fast tuning as
	// client_test.go's connection-refused test (W5 carried review item):
	// Kind()/ExitCode() below are computed from the SAME classifyTransportErr
	// path regardless of how many attempts it took to get there.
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
		t.Errorf("StatusCode = %d, want 0 (the REAL transport error, not a fabricated 403)", apiErr.StatusCode)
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

// TestRunConfigDoctor_HealthProbeUnreachable pins W7's doctor triage: when
// creds are present and valid-shaped but the unauthenticated /api/health
// probe itself can't be reached, doctor must report kind "network" (not
// "auth_failed") — before this, a pure connectivity failure (sandbox block,
// DNS miss) fell through to the /api/user/current check and got
// misdiagnosed as an auth problem when the credentials were never even the
// issue.
func TestRunConfigDoctor_HealthProbeUnreachable(t *testing.T) {
	isolateConfigEnv(t)
	// Same fast retry tuning as the two tests above (W5 carried review item)
	// — connection-refused against /api/health is otherwise retried the full
	// ~7.5s before doctor reports the network-class failure this test pins.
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
