package config

import (
	"strings"
	"testing"
)

// TestSameURL pins the comparison every "is this the URL that key / project
// was configured for" check goes through: scheme, case-insensitive hostname,
// port with the scheme default filled in, path without trailing slashes.
func TestSameURL(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		// The same instance, spelled differently.
		{"https://a.example.com", "https://a.example.com", true},
		{"https://a.example.com/", "https://a.example.com", true},
		{"https://A.example.com/", "https://a.example.com", true},
		{"HTTPS://a.example.com", "https://a.example.com", true},
		{"https://a.example.com:443", "https://a.example.com", true},
		{"https://a.example.com:443/", "https://A.EXAMPLE.COM", true},
		{"http://localhost:80", "http://localhost", true},
		{"http://LOCALHOST:3000/", "http://localhost:3000", true},
		{"https://a.example.com/metabase/", "https://a.example.com/metabase", true},
		{"https://a.example.com:443/metabase//", "https://A.example.com/metabase", true},
		{"http://[::1]:3000", "http://[::1]:3000/", true},

		// Different instances stay different.
		{"https://a.example.com", "https://b.example.com", false},
		{"https://a.example.com", "https://a.example.com.evil.test", false},
		{"https://a.example.com", "https://sub.a.example.com", false},
		{"https://a.example.com:8443", "https://a.example.com", false},
		{"https://a.example.com:80", "https://a.example.com", false}, // 80 is not https's default
		{"http://localhost:443", "http://localhost", false},          // nor 443 http's
		{"http://localhost", "https://localhost", false},
		{"http://localhost:3000", "http://localhost:3001", false},
		{"https://a.example.com/metabase", "https://a.example.com", false},
		{"https://a.example.com/metabase", "https://a.example.com/Metabase", false}, // paths are case-sensitive
		{"https://a.example.com/a", "https://a.example.com/b", false},

		// Not absolute URLs: only an exact (slash-trimmed) match counts.
		{"a.example.com", "a.example.com/", true},
		{"a.example.com", "A.example.com", false},
		{"a.example.com", "https://a.example.com", false},
		{"", "https://a.example.com", false},
		{"https://a.example.com", "", false},
	}
	for _, tc := range cases {
		if got := sameURL(tc.a, tc.b); got != tc.want {
			t.Errorf("sameURL(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
		if got := sameURL(tc.b, tc.a); got != tc.want {
			t.Errorf("sameURL(%q, %q) = %v, want %v (not symmetric)", tc.b, tc.a, got, tc.want)
		}
	}
}

// TestLoadCredentials_PairingComparesURLsNotStrings: METABASE_URL naming the
// default project's host with another case, an explicit default port or a
// trailing slash is the same instance — the project's key, write key and
// default_db all apply. It used to be a credential_mismatch failure (raw
// string compare).
func TestLoadCredentials_PairingComparesURLsNotStrings(t *testing.T) {
	for _, envURL := range []string{
		"https://PROD.example",
		"https://prod.example:443",
		"https://Prod.Example:443/",
		"https://prod.example//",
	} {
		t.Run(envURL, func(t *testing.T) {
			isolate(t)
			writeConfig(t, twoProjects)
			t.Setenv(EnvURL, envURL)

			c, err := LoadCredentials("", "", "")
			if err != nil {
				t.Fatalf("the same host spelled %q must pair with the project's keys: %v", envURL, err)
			}
			if c.APIKey != "prod-key" || c.APIKeySource != "project:production" {
				t.Errorf("api key = %q from %q, want the project's", c.APIKey, c.APIKeySource)
			}
			if c.WriteAPIKey != "prod-write" || c.WriteAPIKeySource != "project:production" {
				t.Errorf("write key = %q from %q, want the project's", c.WriteAPIKey, c.WriteAPIKeySource)
			}
			if c.DefaultDB != 5 {
				t.Errorf("default_db = %d, want the project's 5 (the project describes this host)", c.DefaultDB)
			}
			if len(c.Warnings) > 0 {
				t.Errorf("expected no warnings, got %q", c.Warnings)
			}
			// The URL that is used stays the one that was given (slash-trimmed).
			if want := strings.TrimRight(envURL, "/"); c.URL != want {
				t.Errorf("URL = %q, want %q", c.URL, want)
			}
		})
	}
}

// TestLoadCredentials_PairingStillSeparatesHosts: normalisation must not blur
// what really is another endpoint — another port, scheme or path keeps the
// project's key at home.
func TestLoadCredentials_PairingStillSeparatesHosts(t *testing.T) {
	for _, envURL := range []string{
		"https://prod.example:8443",
		"https://prod.example/other",
		"https://prod.example.evil.test",
	} {
		t.Run(envURL, func(t *testing.T) {
			isolate(t)
			writeConfig(t, twoProjects)
			t.Setenv(EnvURL, envURL)

			c, err := LoadCredentials("", "", "")
			if c != nil {
				t.Errorf("credentials must not be returned alongside an error: %+v", c)
			}
			wantConfigError(t, err, ReasonCredentialMismatch)
		})
	}
}

// TestLoadCredentials_ExplicitProject_EnvRepeatsItInAnotherSpelling: with
// --project, an environment URL that is the project's host in another
// spelling "merely repeats the project" — no override note.
func TestLoadCredentials_ExplicitProject_EnvRepeatsItInAnotherSpelling(t *testing.T) {
	isolate(t)
	writeConfig(t, twoProjects)
	t.Setenv(EnvURL, "https://PROD.example:443/")

	c, err := LoadCredentials("", "", "production")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Warnings) > 0 {
		t.Errorf("expected no warnings, got %q", c.Warnings)
	}
	if c.URL != "https://prod.example" {
		t.Errorf("URL = %q, want the project's", c.URL)
	}
}

// TestLoadCredentials_DroppedWriteKeyFallsBackToReadKey spells out what the
// dropped write key means for the caller: no write key in use (so the client
// writes with the read key), no source recorded, one warning, no key material
// in it — and the mismatched key appears nowhere in the result.
func TestLoadCredentials_DroppedWriteKeyFallsBackToReadKey(t *testing.T) {
	isolate(t)
	writeConfig(t, twoProjects)
	t.Setenv(EnvURL, "https://other.example")
	t.Setenv(EnvAPIKey, "env-key")

	c, err := LoadCredentials("", "", "")
	if err != nil {
		t.Fatalf("a coherent METABASE_URL + METABASE_API_KEY pair must resolve: %v", err)
	}
	if c.WriteAPIKey != "" || c.WriteAPIKeySource != "" {
		t.Errorf("the mismatched write key must be dropped, got %q from %q", c.WriteAPIKey, c.WriteAPIKeySource)
	}
	if c.URL != "https://other.example" || c.APIKey != "env-key" {
		t.Errorf("resolved %q / %q, want the environment pair", c.URL, c.APIKey)
	}
	if len(c.Warnings) != 1 {
		t.Fatalf("expected exactly one warning, got %q", c.Warnings)
	}
	w := c.Warnings[0]
	for _, s := range []string{"write key", "project:production", "https://prod.example", "https://other.example", "not used", "writes will use the API key"} {
		if !strings.Contains(w, s) {
			t.Errorf("warning should mention %q: %q", s, w)
		}
	}
	if strings.Contains(w, "prod-write") || strings.Contains(w, "env-key") {
		t.Errorf("warning leaks key material: %q", w)
	}
	// The default project describes another host: its default_db stays out too.
	if c.DefaultDB != DefaultDatabase {
		t.Errorf("default_db = %d, want the built-in %d", c.DefaultDB, DefaultDatabase)
	}
}
