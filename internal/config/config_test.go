package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// isolate points config resolution at a throwaway dir and neutralizes ambient
// METABASE_* / MBX_* env vars, so a developer's real shell/config can't taint
// the test.
func isolate(t *testing.T) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)
	t.Setenv(EnvURL, "")
	t.Setenv(EnvAPIKey, "")
	t.Setenv(EnvWriteAPIKey, "")
	t.Setenv(EnvDefaultDB, "")
	t.Setenv(EnvAuditDB, "")
}

// writeConfig writes raw TOML to the (isolated) config path — raw rather than
// via Save so tests can also produce files Save never would (malformed TOML,
// invalid profiles).
func writeConfig(t *testing.T, content string) {
	t.Helper()
	path, err := Path()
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

// wantConfigError asserts err is a *ConfigError with the given reason and the
// typed contract main.go / the error envelope dispatch on.
func wantConfigError(t *testing.T, err error, reason string) *ConfigError {
	t.Helper()
	var ce *ConfigError
	if !errors.As(err, &ce) {
		t.Fatalf("want *ConfigError (reason %q), got %T: %v", reason, err, err)
	}
	if ce.Reason != reason {
		t.Errorf("Reason = %q, want %q (%v)", ce.Reason, reason, err)
	}
	if ce.Kind() != "config_error" {
		t.Errorf("Kind() = %q, want config_error", ce.Kind())
	}
	var ec interface{ ExitCode() int }
	if !errors.As(err, &ec) || ec.ExitCode() != 3 {
		t.Errorf("errors.As(ExitCode) must yield 3 (main.go's dispatch), got %v", err)
	}
	var nc *NoCredentialsError
	if errors.As(err, &nc) {
		t.Errorf("a config error must not also read as auth_missing: %v", err)
	}
	return ce
}

// twoProjects is the fixture most resolution cases share: a default project
// and a second one on a different host, each with its own keys.
const twoProjects = `
default_project = "production"

[projects.production]
url = "https://prod.example"
api_key = "prod-key"
write_api_key = "prod-write"
default_db = 5

[projects.staging]
url = "https://staging.example/"
api_key = "staging-key"
`

func TestLoadCredentials_Resolution(t *testing.T) {
	type want struct {
		url, key, write        string
		urlSrc, keySrc, wrtSrc string
		project                string
		warn                   []string // each must appear in some warning
		noWarn                 bool
	}
	cases := []struct {
		name       string
		config     string // "" = no config file
		env        map[string]string
		urlFlag    string
		keyFlag    string
		project    string
		wantReason string   // non-empty = *ConfigError with this reason
		errHas     []string // substrings the error must contain
		noCreds    bool     // want ErrNoCredentials
		want       want
	}{
		// --- no --project: flag > env > default project, as before ---------
		{
			name: "env only, no config",
			env:  map[string]string{EnvURL: "https://env.example/", EnvAPIKey: "env-key", EnvWriteAPIKey: "env-write"},
			want: want{url: "https://env.example", key: "env-key", write: "env-write", urlSrc: "env", keySrc: "env", wrtSrc: "env", noWarn: true},
		},
		{
			name:   "default project only",
			config: twoProjects,
			want: want{url: "https://prod.example", key: "prod-key", write: "prod-write",
				urlSrc: "project:production", keySrc: "project:production", wrtSrc: "project:production", project: "production", noWarn: true},
		},
		{
			name:   "env repeats the default project's url: project key is fine",
			config: twoProjects,
			env:    map[string]string{EnvURL: "https://prod.example/"},
			want: want{url: "https://prod.example", key: "prod-key", write: "prod-write",
				urlSrc: "env", keySrc: "project:production", wrtSrc: "project:production", project: "production", noWarn: true},
		},
		{
			name:   "env key-only + project url is allowed",
			config: twoProjects,
			env:    map[string]string{EnvAPIKey: "env-key"},
			want: want{url: "https://prod.example", key: "env-key", write: "prod-write",
				urlSrc: "project:production", keySrc: "env", wrtSrc: "project:production", project: "production", noWarn: true},
		},
		{
			name:       "env url + project key on another host: pairing error",
			config:     twoProjects,
			env:        map[string]string{EnvURL: "https://other.example"},
			wantReason: ReasonCredentialMismatch,
			errHas:     []string{"project:production", "https://prod.example", "https://other.example", EnvURL, "--api-key", "--project"},
		},
		{
			name:       "--url flag + project key on another host: pairing error",
			config:     twoProjects,
			urlFlag:    "https://other.example",
			wantReason: ReasonCredentialMismatch,
			errHas:     []string{"project:production", "--url flag", "https://other.example"},
		},
		{
			name:       "--url flag + env key paired with a different METABASE_URL: pairing error",
			env:        map[string]string{EnvURL: "https://env.example", EnvAPIKey: "env-key"},
			urlFlag:    "https://other.example",
			wantReason: ReasonCredentialMismatch,
			errHas:     []string{EnvAPIKey, "https://env.example", "https://other.example"},
		},
		{
			name:    "--url flag + key-only env is allowed",
			env:     map[string]string{EnvAPIKey: "env-key"},
			urlFlag: "https://other.example",
			want:    want{url: "https://other.example", key: "env-key", urlSrc: "flag", keySrc: "env", noWarn: true},
		},
		{
			// Was a hard credential_mismatch failure: every command — reads
			// and `config show` included — failed over a write key none of
			// them would have sent anywhere.
			name:   "env url+key are a coherent pair: the default project's write key for another host is dropped, with a note",
			config: twoProjects,
			env:    map[string]string{EnvURL: "https://other.example", EnvAPIKey: "env-key"},
			want: want{url: "https://other.example", key: "env-key", write: "",
				urlSrc: "env", keySrc: "env", project: "production",
				warn: []string{"write key", "project:production", "https://prod.example", "https://other.example", "not used", EnvAPIKey}},
		},
		{
			name:    "--url flag + key-only env: the default project's write key for another host is dropped, with a note",
			config:  twoProjects,
			env:     map[string]string{EnvAPIKey: "env-key"},
			urlFlag: "https://other.example",
			want: want{url: "https://other.example", key: "env-key", write: "",
				urlSrc: "flag", keySrc: "env", project: "production",
				warn: []string{"write key", "project:production", "not used"}},
		},
		{
			// The read-key check is still a hard failure, and comes first: a
			// write key that would also have been dropped does not soften it.
			name:       "--url flag + env key and write key paired with a different METABASE_URL: the read key still fails",
			env:        map[string]string{EnvURL: "https://env.example", EnvAPIKey: "env-key", EnvWriteAPIKey: "env-write"},
			urlFlag:    "https://other.example",
			wantReason: ReasonCredentialMismatch,
			errHas:     []string{EnvAPIKey, "https://env.example", "https://other.example"},
		},
		{
			name:   "env url+key+write key together shadow the default project entirely",
			config: twoProjects,
			env:    map[string]string{EnvURL: "https://other.example", EnvAPIKey: "env-key", EnvWriteAPIKey: "env-write"},
			want: want{url: "https://other.example", key: "env-key", write: "env-write",
				urlSrc: "env", keySrc: "env", wrtSrc: "env", project: "production", noWarn: true},
		},
		{
			name:    "explicit --url and --api-key: a write key paired elsewhere is left out, with a note",
			config:  twoProjects,
			urlFlag: "https://other.example",
			keyFlag: "flag-key",
			want: want{url: "https://other.example", key: "flag-key", write: "",
				urlSrc: "flag", keySrc: "flag", project: "production", warn: []string{"write key", "project:production", "not used"}},
		},
		{
			name:    "flags beat env; env write key paired with METABASE_URL does not follow --url",
			env:     map[string]string{EnvURL: "https://env.example", EnvAPIKey: "env-key", EnvWriteAPIKey: "env-write"},
			urlFlag: "https://flag.example/",
			keyFlag: "flag-key",
			want: want{url: "https://flag.example", key: "flag-key", write: "",
				urlSrc: "flag", keySrc: "flag", warn: []string{EnvWriteAPIKey, "https://env.example", "not used"}},
		},
		{
			name:    "--api-key flag is never pairing-checked",
			config:  twoProjects,
			env:     map[string]string{EnvURL: "https://prod.example"},
			keyFlag: "flag-key",
			want: want{url: "https://prod.example", key: "flag-key", write: "prod-write",
				urlSrc: "env", keySrc: "flag", wrtSrc: "project:production", project: "production", noWarn: true},
		},
		{
			name:    "nothing anywhere: auth_missing",
			noCreds: true,
		},
		{
			name:    "url but no key anywhere: auth_missing",
			env:     map[string]string{EnvURL: "https://env.example"},
			noCreds: true,
		},
		{
			name:       "default_project names a missing block",
			config:     "default_project = \"gone\"\n[projects.production]\nurl = \"https://prod.example\"\napi_key = \"k\"\n",
			env:        map[string]string{EnvURL: "https://env.example", EnvAPIKey: "env-key"},
			wantReason: ReasonUnknownProject,
			errHas:     []string{"default_project", "gone", "production"},
		},

		// --- explicit --project: the project is the unit -------------------
		{
			name:    "explicit project beats env and says so",
			config:  twoProjects,
			env:     map[string]string{EnvURL: "https://env.example", EnvAPIKey: "env-key", EnvWriteAPIKey: "env-write"},
			project: "staging",
			want: want{url: "https://staging.example", key: "staging-key", write: "",
				urlSrc: "project:staging", keySrc: "project:staging", project: "staging",
				warn: []string{"--project staging overrides", EnvURL, EnvAPIKey, EnvWriteAPIKey, "from the environment"}},
		},
		{
			name:    "explicit project, env merely repeats it: no note",
			config:  twoProjects,
			env:     map[string]string{EnvURL: "https://prod.example/", EnvAPIKey: "prod-key", EnvWriteAPIKey: "prod-write"},
			project: "production",
			want: want{url: "https://prod.example", key: "prod-key", write: "prod-write",
				urlSrc: "project:production", keySrc: "project:production", wrtSrc: "project:production", project: "production", noWarn: true},
		},
		{
			name:       "--project with no config file, even though env has credentials",
			env:        map[string]string{EnvURL: "https://env.example", EnvAPIKey: "env-key"},
			project:    "staging",
			wantReason: ReasonNoConfigFile,
			errHas:     []string{"staging", "no config file", "mbx config add"},
		},
		{
			name:       "unknown --project",
			config:     twoProjects,
			env:        map[string]string{EnvURL: "https://env.example", EnvAPIKey: "env-key"},
			project:    "does-not-exist",
			wantReason: ReasonUnknownProject,
			errHas:     []string{"does-not-exist", "not found", "[production staging]"},
		},
		{
			name:       "explicit project without api_key does not fall back to env",
			config:     "[projects.half]\nurl = \"https://half.example\"\n",
			env:        map[string]string{EnvURL: "https://env.example", EnvAPIKey: "env-key"},
			project:    "half",
			wantReason: ReasonIncompleteProject,
			errHas:     []string{"half", "api_key", "--api-key"},
		},
		{
			name:       "explicit project + --url to another host keeps the project key home",
			config:     twoProjects,
			project:    "staging",
			urlFlag:    "https://other.example",
			wantReason: ReasonCredentialMismatch,
			errHas:     []string{"project:staging", "https://staging.example", "https://other.example"},
		},
		{
			name:    "explicit project + --url + --api-key: both flags win",
			config:  twoProjects,
			project: "staging",
			urlFlag: "https://other.example",
			keyFlag: "flag-key",
			want:    want{url: "https://other.example", key: "flag-key", urlSrc: "flag", keySrc: "flag", project: "staging", noWarn: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			if tc.config != "" {
				writeConfig(t, tc.config)
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			c, err := LoadCredentials(tc.urlFlag, tc.keyFlag, tc.project)

			switch {
			case tc.noCreds:
				if err != ErrNoCredentials {
					t.Fatalf("want ErrNoCredentials, got %v", err)
				}
				return
			case tc.wantReason != "":
				if c != nil {
					t.Errorf("credentials must not be returned alongside an error: %+v", c)
				}
				wantConfigError(t, err, tc.wantReason)
				for _, s := range tc.errHas {
					if !strings.Contains(err.Error(), s) {
						t.Errorf("error should mention %q: %v", s, err)
					}
				}
				for _, secret := range []string{"prod-key", "prod-write", "staging-key", "env-key", "env-write", "flag-key"} {
					if strings.Contains(err.Error(), secret) {
						t.Errorf("error leaks key material %q: %v", secret, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			got := want{url: c.URL, key: c.APIKey, write: c.WriteAPIKey,
				urlSrc: c.URLSource, keySrc: c.APIKeySource, wrtSrc: c.WriteAPIKeySource, project: c.ProjectName}
			exp := tc.want
			exp.warn, exp.noWarn = nil, false
			if !reflect.DeepEqual(got, exp) {
				t.Errorf("resolved\n got %+v\nwant %+v", got, exp)
			}

			all := strings.Join(c.Warnings, "\n")
			if tc.want.noWarn && len(c.Warnings) > 0 {
				t.Errorf("expected no warnings, got %q", c.Warnings)
			}
			for _, s := range tc.want.warn {
				if !strings.Contains(all, s) {
					t.Errorf("warnings should mention %q, got %q", s, c.Warnings)
				}
			}
			for _, secret := range []string{"prod-key", "prod-write", "staging-key", "env-key", "env-write", "flag-key"} {
				if strings.Contains(all, secret) {
					t.Errorf("warning leaks key material %q: %q", secret, c.Warnings)
				}
			}
		})
	}
}

// TestLoadCredentials_BadConfigFile pins that a config file mbx cannot use is
// reported as such — never swallowed into the misleading "METABASE_URL and
// METABASE_API_KEY required", and never bypassed just because flags or the
// environment could have supplied credentials.
func TestLoadCredentials_BadConfigFile(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(t *testing.T)
		env     bool // also provide complete env credentials
		urlFlag string
		keyFlag string
	}{
		{name: "malformed TOML, no other credentials", setup: func(t *testing.T) { writeConfig(t, "default_project = \n[projects") }},
		{name: "malformed TOML, env credentials present", setup: func(t *testing.T) { writeConfig(t, "this is = = not toml") }, env: true},
		{name: "malformed TOML, flag credentials present", setup: func(t *testing.T) { writeConfig(t, "[projects.p\nurl = 1") },
			urlFlag: "https://flag.example", keyFlag: "flag-key"},
		{name: "wrong type for a known key", setup: func(t *testing.T) { writeConfig(t, "[projects.p]\ndefault_db = \"two\"\n") }, env: true},
		{name: "unreadable (config path is a directory)", setup: func(t *testing.T) {
			path, err := Path()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}, env: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			tc.setup(t)
			if tc.env {
				t.Setenv(EnvURL, "https://env.example")
				t.Setenv(EnvAPIKey, "env-key")
			}
			_, err := LoadCredentials(tc.urlFlag, tc.keyFlag, "")
			ce := wantConfigError(t, err, ReasonConfigFile)
			path, _ := Path()
			if !strings.Contains(ce.Error(), path) {
				t.Errorf("error should name the config file %s: %v", path, ce)
			}
			if errors.Unwrap(ce) == nil {
				t.Error("the underlying parse/read error should stay reachable via Unwrap")
			}
			if _, loadErr := Load(); loadErr == nil {
				t.Error("Load() itself must report the same failure (config add relies on it)")
			}
		})
	}
}

// TestLoad_NoFile pins what still counts as "no config file": the file being
// absent, and a config path that cannot exist at all.
func TestLoad_NoFile(t *testing.T) {
	t.Run("absent", func(t *testing.T) {
		isolate(t)
		cfg, err := Load()
		if cfg != nil || err != nil {
			t.Fatalf("Load() = %v, %v; want nil, nil", cfg, err)
		}
	})
	t.Run("XDG_CONFIG_HOME is a file", func(t *testing.T) {
		isolate(t)
		notADir := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(notADir, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_CONFIG_HOME", notADir)
		cfg, err := Load()
		if cfg != nil || err != nil {
			t.Fatalf("Load() = %v, %v; want nil, nil", cfg, err)
		}
		if _, err := LoadCredentials("https://flag.example", "flag-key", ""); err != nil {
			t.Fatalf("flag credentials must still resolve: %v", err)
		}
	})
}

func TestLoadCredentials_DefaultDB(t *testing.T) {
	const withDB = "default_project = \"p\"\n[projects.p]\nurl = \"https://p.example\"\napi_key = \"k\"\ndefault_db = 5\n"
	const withoutDB = "default_project = \"p\"\n[projects.p]\nurl = \"https://p.example\"\napi_key = \"k\"\n"
	cases := []struct {
		name    string
		config  string
		env     string // MBX_DEFAULT_DB
		project string
		want    int
		wantErr bool
	}{
		{name: "nothing set: fleet default", config: withoutDB, want: DefaultDatabase},
		{name: "project default_db", config: withDB, want: 5},
		{name: "env beats the default project", config: withDB, env: "7", want: 7},
		{name: "explicit project beats env", config: withDB, env: "7", project: "p", want: 5},
		{name: "explicit project without default_db falls back to env", config: withoutDB, env: "7", project: "p", want: 7},
		{name: "explicit project, nothing set", config: withoutDB, project: "p", want: DefaultDatabase},
		{name: "trailing garbage is rejected, not truncated", config: withDB, env: "2abc", wantErr: true},
		{name: "zero", config: withDB, env: "0", wantErr: true},
		{name: "negative", config: withDB, env: "-3", wantErr: true},
		{name: "surrounding space", config: withDB, env: " 4", wantErr: true},
		{name: "float", config: withDB, env: "2.0", wantErr: true},
		{name: "invalid env is an error even when an explicit project would win", config: withDB, env: "abc", project: "p", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			writeConfig(t, tc.config)
			t.Setenv(EnvDefaultDB, tc.env)
			c, err := LoadCredentials("", "", tc.project)
			if tc.wantErr {
				ce := wantConfigError(t, err, ReasonInvalidEnv)
				if !strings.Contains(ce.Error(), EnvDefaultDB) {
					t.Errorf("error should name %s: %v", EnvDefaultDB, ce)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.DefaultDB != tc.want {
				t.Errorf("DefaultDB = %d, want %d", c.DefaultDB, tc.want)
			}
		})
	}
}

// profileConfig is the instance-profile schema, as documented.
const profileConfig = `
default_project = "production"

[projects.production]
url = "https://prod.example"
api_key = "prod-key"
default_db = 4
audit_db = 69

[projects.production.db_aliases.prod]
engine = "mysql"
name   = "^production .* replica$"

[projects.production.db_aliases.clickhouse]
engine = "clickhouse"

[[projects.production.gotchas]]
table  = "ordini"
column = "stato"
hint   = "use state"

[[projects.production.gotchas]]
table  = "events"
column = "ts"
hint   = "use event_time"
db     = 35

[[projects.production.alias_seeds]]
alias  = "orders-by-product"
search = "Order Distributions per ProductType"

[projects.bare]
url = "https://bare.example"
api_key = "bare-key"
`

func TestLoadCredentials_Profile(t *testing.T) {
	wantAliases := map[string]DBAlias{
		"prod":       {Engine: "mysql", Name: "^production .* replica$"},
		"clickhouse": {Engine: "clickhouse"},
	}
	wantGotchas := []Gotcha{
		{DB: 4, Table: "ordini", Column: "stato", Hint: "use state"}, // db omitted -> project default_db
		{DB: 35, Table: "events", Column: "ts", Hint: "use event_time"},
	}
	wantSeeds := []AliasSeed{{Alias: "orders-by-product", Search: "Order Distributions per ProductType"}}

	cases := []struct {
		name        string
		noConfig    bool
		env         map[string]string
		urlFlag     string
		keyFlag     string
		project     string
		wantAudit   int
		wantProfile bool
		wantReason  string
	}{
		{name: "default project's profile", wantAudit: 69, wantProfile: true},
		{name: "explicit project's profile", project: "production", wantAudit: 69, wantProfile: true},
		{name: "MBX_AUDIT_DB beats the default project", env: map[string]string{EnvAuditDB: "70"}, wantAudit: 70, wantProfile: true},
		{name: "explicit project beats MBX_AUDIT_DB", env: map[string]string{EnvAuditDB: "70"}, project: "production", wantAudit: 69, wantProfile: true},
		{name: "explicit project without audit_db falls back to MBX_AUDIT_DB", env: map[string]string{EnvAuditDB: "70"}, project: "bare", wantAudit: 70},
		{name: "project without a profile", project: "bare"},
		{name: "MBX_DEFAULT_DB does not move a gotcha's implied db", env: map[string]string{EnvDefaultDB: "9"}, wantAudit: 69, wantProfile: true},
		{name: "strict MBX_AUDIT_DB", env: map[string]string{EnvAuditDB: "69x"}, wantReason: ReasonInvalidEnv},
		{name: "MBX_AUDIT_DB=0 is not a way to spell unset", env: map[string]string{EnvAuditDB: "0"}, wantReason: ReasonInvalidEnv},
		{name: "flags/env with no project: empty profile, env audit db still applies", noConfig: true,
			env: map[string]string{EnvAuditDB: "70"}, urlFlag: "https://flag.example", keyFlag: "flag-key", wantAudit: 70},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			if !tc.noConfig {
				writeConfig(t, profileConfig)
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			c, err := LoadCredentials(tc.urlFlag, tc.keyFlag, tc.project)
			if tc.wantReason != "" {
				wantConfigError(t, err, tc.wantReason)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.AuditDB != tc.wantAudit {
				t.Errorf("AuditDB = %d, want %d", c.AuditDB, tc.wantAudit)
			}
			if !tc.wantProfile {
				if len(c.DBAliases) != 0 || len(c.Gotchas) != 0 || len(c.AliasSeeds) != 0 {
					t.Errorf("expected an empty profile, got aliases=%v gotchas=%v seeds=%v", c.DBAliases, c.Gotchas, c.AliasSeeds)
				}
				return
			}
			if !reflect.DeepEqual(c.DBAliases, wantAliases) {
				t.Errorf("DBAliases = %+v, want %+v", c.DBAliases, wantAliases)
			}
			if !reflect.DeepEqual(c.Gotchas, wantGotchas) {
				t.Errorf("Gotchas = %+v, want %+v", c.Gotchas, wantGotchas)
			}
			if !reflect.DeepEqual(c.AliasSeeds, wantSeeds) {
				t.Errorf("AliasSeeds = %+v, want %+v", c.AliasSeeds, wantSeeds)
			}
		})
	}
}

// TestLoadCredentials_ProfileStaysWithItsHost pins that the implicit default
// project lends default_db and its instance profile only to its own url: when
// --url or METABASE_URL points at another host, that project's database ids,
// aliases, gotchas and alias seeds describe a different Metabase and must not
// be applied there. Ambient MBX_* ids still apply, and an explicit --project
// is the caller naming the unit.
func TestLoadCredentials_ProfileStaysWithItsHost(t *testing.T) {
	cases := []struct {
		name          string
		env           map[string]string
		urlFlag       string
		keyFlag       string
		project       string
		wantURL       string
		wantDefaultDB int
		wantAudit     int
		wantProfile   bool
	}{
		{name: "default project on its own url", wantURL: "https://prod.example", wantDefaultDB: 4, wantAudit: 69, wantProfile: true},
		{name: "METABASE_URL repeats the project's url (trailing slash)", env: map[string]string{EnvURL: "https://prod.example/"},
			wantURL: "https://prod.example", wantDefaultDB: 4, wantAudit: 69, wantProfile: true},
		{name: "--url + --api-key to another host", urlFlag: "https://other.example", keyFlag: "flag-key",
			wantURL: "https://other.example", wantDefaultDB: DefaultDatabase},
		{name: "METABASE_URL + METABASE_API_KEY to another host", env: map[string]string{EnvURL: "https://other.example", EnvAPIKey: "env-key"},
			wantURL: "https://other.example", wantDefaultDB: DefaultDatabase},
		{name: "another host: ambient MBX_* ids still apply",
			env:     map[string]string{EnvURL: "https://other.example", EnvAPIKey: "env-key", EnvDefaultDB: "9", EnvAuditDB: "70"},
			wantURL: "https://other.example", wantDefaultDB: 9, wantAudit: 70},
		{name: "explicit --project keeps its profile even with --url elsewhere", project: "production",
			urlFlag: "https://tunnel.example", keyFlag: "flag-key",
			wantURL: "https://tunnel.example", wantDefaultDB: 4, wantAudit: 69, wantProfile: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			writeConfig(t, profileConfig)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			c, err := LoadCredentials(tc.urlFlag, tc.keyFlag, tc.project)
			if err != nil {
				t.Fatal(err)
			}
			if c.URL != tc.wantURL {
				t.Errorf("URL = %q, want %q", c.URL, tc.wantURL)
			}
			if c.DefaultDB != tc.wantDefaultDB {
				t.Errorf("DefaultDB = %d, want %d", c.DefaultDB, tc.wantDefaultDB)
			}
			if c.AuditDB != tc.wantAudit {
				t.Errorf("AuditDB = %d, want %d", c.AuditDB, tc.wantAudit)
			}
			gotProfile := len(c.DBAliases) != 0 || len(c.Gotchas) != 0 || len(c.AliasSeeds) != 0
			if gotProfile != tc.wantProfile {
				t.Errorf("profile applied = %v, want %v (aliases=%v gotchas=%v seeds=%v)",
					gotProfile, tc.wantProfile, c.DBAliases, c.Gotchas, c.AliasSeeds)
			}
		})
	}
}

// TestDBAlias_NameRegexp pins the matching contract consumers rely on: Name
// is a Go regexp, case-insensitive, unanchored unless it anchors itself.
func TestDBAlias_NameRegexp(t *testing.T) {
	re, err := DBAlias{Name: "^production .* replica$"}.NameRegexp()
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{
		"Production MySQL Replica":  true,
		"production x replica":      true,
		"Production MySQL Replica2": false,
		"staging replica":           false,
	} {
		if got := re.MatchString(name); got != want {
			t.Errorf("match(%q) = %v, want %v", name, got, want)
		}
	}
	if re, err := (DBAlias{}).NameRegexp(); err != nil || !re.MatchString("anything") {
		t.Errorf("an empty Name must match every database name (err=%v)", err)
	}
}

func TestLoad_ProfileValidation(t *testing.T) {
	const head = "default_project = \"p\"\n[projects.p]\nurl = \"https://p.example\"\napi_key = \"k\"\n"
	cases := []struct {
		name   string
		body   string
		errHas []string
	}{
		{"db alias name is not a regexp", "[projects.p.db_aliases.prod]\nengine = \"mysql\"\nname = \"prod(\"\n", []string{"db_aliases.prod", "regexp"}},
		{"db alias with neither engine nor name", "[projects.p.db_aliases.prod]\n", []string{"db_aliases.prod", "engine"}},
		{"gotcha without hint", "[[projects.p.gotchas]]\ntable = \"t\"\ncolumn = \"c\"\n", []string{"gotchas[0]", "hint"}},
		{"gotcha without table", "[[projects.p.gotchas]]\ncolumn = \"c\"\nhint = \"h\"\n", []string{"gotchas[0]", "table"}},
		{"second gotcha without column", "[[projects.p.gotchas]]\ntable = \"t\"\ncolumn = \"c\"\nhint = \"h\"\n[[projects.p.gotchas]]\ntable = \"t\"\nhint = \"h\"\n", []string{"gotchas[1]", "column"}},
		{"gotcha with a negative db", "[[projects.p.gotchas]]\ntable = \"t\"\ncolumn = \"c\"\nhint = \"h\"\ndb = -1\n", []string{"gotchas[0]", "db"}},
		{"alias seed without search", "[[projects.p.alias_seeds]]\nalias = \"a\"\n", []string{"alias_seeds[0]", "search"}},
		{"alias seed without alias", "[[projects.p.alias_seeds]]\nsearch = \"s\"\n", []string{"alias_seeds[0]", "alias"}},
		{"negative audit_db", "audit_db = -1\n", []string{"audit_db"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			writeConfig(t, head+tc.body)

			_, loadErr := Load()
			wantConfigError(t, loadErr, ReasonInvalidProfile)

			// Complete env credentials do not paper over a broken profile.
			t.Setenv(EnvURL, "https://p.example")
			t.Setenv(EnvAPIKey, "env-key")
			_, err := LoadCredentials("", "", "")
			ce := wantConfigError(t, err, ReasonInvalidProfile)
			for _, s := range append(tc.errHas, "[projects.p]") {
				if !strings.Contains(ce.Error(), s) {
					t.Errorf("error should mention %q: %v", s, ce)
				}
			}
		})
	}
}

// TestSave_ProfileRoundTripAndLeanOutput pins both halves of the omitempty
// contract: a profile survives Save/Load intact, and a project without one
// (what `config add` writes) gains no profile keys in the file.
func TestSave_ProfileRoundTripAndLeanOutput(t *testing.T) {
	isolate(t)
	full := Project{
		URL: "https://prod.example", APIKey: "k", DefaultDB: 4, AuditDB: 69,
		DBAliases:  map[string]DBAlias{"prod": {Engine: "mysql", Name: "^production"}},
		Gotchas:    []Gotcha{{Table: "ordini", Column: "stato", Hint: "use state"}, {DB: 35, Table: "t", Column: "c", Hint: "h"}},
		AliasSeeds: []AliasSeed{{Alias: "funnel", Search: "Website Funnel Trend"}},
	}
	lean := Project{URL: "https://lean.example", APIKey: "k2"}
	if err := Save(&Config{DefaultProject: "full", Projects: map[string]Project{"full": full, "lean": lean}}); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Projects["full"], full) {
		t.Errorf("profile did not round-trip:\n got %+v\nwant %+v", cfg.Projects["full"], full)
	}
	if !reflect.DeepEqual(cfg.Projects["lean"], lean) {
		t.Errorf("lean project did not round-trip: %+v", cfg.Projects["lean"])
	}

	if err := Save(&Config{DefaultProject: "lean", Projects: map[string]Project{"lean": lean}}); err != nil {
		t.Fatal(err)
	}
	path, _ := Path()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"audit_db", "db_aliases", "gotchas", "alias_seeds"} {
		if strings.Contains(string(raw), key) {
			t.Errorf("a project without a profile must not write %q:\n%s", key, raw)
		}
	}
}

// TestNoCredentialsError_Typed pins the W6 contract: NoCredentialsError
// implements Kind()/ExitCode() so main.go's errors.As probe maps a missing-
// credentials failure to the fleet auth exit code (2), and the shared
// ErrNoCredentials sentinel still satisfies errors.Is for any call site that
// predates the typed error.
func TestNoCredentialsError_Typed(t *testing.T) {
	isolate(t)
	_, err := LoadCredentials("", "", "")

	var nc *NoCredentialsError
	if !errors.As(err, &nc) {
		t.Fatalf("expected *NoCredentialsError, got %T", err)
	}
	if nc.Kind() != "auth_missing" {
		t.Errorf("Kind() = %q, want auth_missing", nc.Kind())
	}
	if nc.ExitCode() != 2 {
		t.Errorf("ExitCode() = %d, want 2", nc.ExitCode())
	}
	if !errors.Is(err, ErrNoCredentials) {
		t.Error("errors.Is(err, ErrNoCredentials) must still hold for the typed error")
	}

	var ec interface{ ExitCode() int }
	if !errors.As(err, &ec) || ec.ExitCode() != 2 {
		t.Error("errors.As against the generic ExitCode() interface must yield 2 (main.go's dispatch mechanism)")
	}
}

// TestLoadCredentials_SchemeGuard pins W14's extension of SEC-001 (originally
// `config add`-only, Wave 2) to LoadCredentials itself — every credential-
// resolution path (flag, env, project block) now enforces the scheme guard,
// not just the one that writes a new config entry.
func TestLoadCredentials_SchemeGuard(t *testing.T) {
	cases := []struct {
		name    string
		url     string
		wantErr bool
	}{
		{"https ok", "https://metabase.example.com", false},
		{"http+localhost ok", "http://localhost:3000", false},
		{"http+localhost mixed case ok", "http://LOCALHOST:3000", false},
		{"http+127.0.0.1 ok", "http://127.0.0.1:3000", false},
		{"http+remote rejected", "http://metabase.example.com", true},
		{"ftp rejected", "ftp://metabase.example.com", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			c, err := LoadCredentials(tc.url, "key", "")
			if (err != nil) != tc.wantErr {
				t.Fatalf("LoadCredentials(%q) err=%v, wantErr=%v", tc.url, err, tc.wantErr)
			}
			if tc.wantErr {
				var schemeErr *InvalidURLSchemeError
				if !errors.As(err, &schemeErr) {
					t.Fatalf("expected *InvalidURLSchemeError, got %T: %v", err, err)
				}
				if schemeErr.Kind() != "validation" {
					t.Errorf("Kind() = %q, want validation", schemeErr.Kind())
				}
				if schemeErr.ExitCode() != 3 {
					t.Errorf("ExitCode() = %d, want 3", schemeErr.ExitCode())
				}
			} else if c == nil {
				t.Fatal("expected non-nil Credentials on success")
			}
		})
	}
}

// TestLoadCredentials_SchemeGuardCoversProjectURL: the guard also applies to
// a URL that came from a (hand-edited) project block.
func TestLoadCredentials_SchemeGuardCoversProjectURL(t *testing.T) {
	isolate(t)
	writeConfig(t, "default_project = \"p\"\n[projects.p]\nurl = \"http://metabase.example.com\"\napi_key = \"k\"\n")
	_, err := LoadCredentials("", "", "")
	var schemeErr *InvalidURLSchemeError
	if !errors.As(err, &schemeErr) {
		t.Fatalf("expected *InvalidURLSchemeError, got %T: %v", err, err)
	}
}

// TestSave_FileIs0600 pins the secret-at-rest perm: the config holds API keys.
func TestSave_FileIs0600(t *testing.T) {
	isolate(t)
	cfg := &Config{
		DefaultProject: "p",
		Projects:       map[string]Project{"p": {URL: "https://x", APIKey: "k"}},
	}
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	path, err := Path()
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("config file perms = %o, want 600", perm)
	}
}
