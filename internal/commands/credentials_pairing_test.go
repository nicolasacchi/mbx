package commands

// The credential pairing rules seen from the command line: a coherent
// METABASE_URL + METABASE_API_KEY pair for one instance must work even when
// the default project — another instance — has a write_api_key. That write key
// is simply not used (with a note); it used to fail every command with exit 3.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/config"
)

const otherInstanceConfig = `default_project = "production"

[projects.production]
url = "https://prod.example"
api_key = "prod-key-0123456789"
write_api_key = "prod-write-0123456789"
default_db = 5
`

func TestConfigShow_UnusedWriteKeyForAnotherHostIsDroppedWithANote(t *testing.T) {
	isolateConfigEnv(t)
	writeRawConfig(t, otherInstanceConfig)
	t.Setenv(config.EnvURL, "https://other.example")
	t.Setenv(config.EnvAPIKey, "env-key-0123456789")

	stdout, stderr, err := executeMbx(t, "config", "show")
	if err != nil {
		t.Fatalf("config show must work for a coherent env pair: %v\n%s", err, stderr)
	}
	if lines := envelopeLines(stderr); len(lines) != 0 {
		t.Errorf("no envelope expected: %q", lines)
	}
	for field, want := range map[string]string{
		"url":            "https://other.example",
		"url_source":     "env",
		"api_key_source": "env",
		"has_write_key":  "false",
		"write_api_key":  "",
		"default_db":     "2", // the project's default_db describes another host
	} {
		if got := gjson.Get(stdout, field).String(); got != want {
			t.Errorf("%s = %q, want %q\n%s", field, got, want, stdout)
		}
	}
	if gjson.Get(stdout, "write_api_key_source").Exists() {
		t.Errorf("no write key is in use, so no source: %s", stdout)
	}
	warning := gjson.Get(stdout, "warnings.0").String()
	for _, want := range []string{"write key", "project:production", "https://prod.example", "https://other.example", "not used"} {
		if !strings.Contains(warning, want) {
			t.Errorf("the warning should mention %q, got: %q", want, warning)
		}
	}
	if strings.Contains(stdout+stderr, "prod-write-0123456789") {
		t.Errorf("the dropped write key leaked:\n%s\n%s", stdout, stderr)
	}
}

// TestRead_UnusedWriteKeyForAnotherHost: a plain read goes out with the
// environment's key — and only that key — and the note lands on stderr.
func TestRead_UnusedWriteKeyForAnotherHost(t *testing.T) {
	isolateConfigEnv(t)
	writeRawConfig(t, otherInstanceConfig)

	var mu sync.Mutex
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		keys = append(keys, r.Header.Get("X-API-Key"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"data":[{"id":2,"name":"Other","engine":"mysql"}]}`))
	}))
	defer srv.Close()
	t.Setenv(config.EnvURL, srv.URL)
	t.Setenv(config.EnvAPIKey, "env-key-0123456789")

	stdout, stderr, err := executeMbx(t, "databases", "list", "--json")
	if err != nil {
		t.Fatalf("a read with a coherent env pair must work: %v\n%s", err, stderr)
	}
	if got := gjson.Get(stdout, "0.name").String(); got != "Other" {
		t.Errorf("unexpected output: %s", stdout)
	}
	if !strings.Contains(stderr, "note: write key from project:production") || !strings.Contains(stderr, "not used") {
		t.Errorf("expected the dropped-write-key note on stderr, got: %q", stderr)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(keys) == 0 {
		t.Fatal("the server saw no request")
	}
	for _, k := range keys {
		if k != "env-key-0123456789" {
			t.Errorf("request carried key %q, want only the environment's key", k)
		}
	}
}

// TestConfigShow_SameHostInAnotherSpellingPairs: METABASE_URL naming the
// default project's host with other casing / an explicit default port is the
// same instance, so the project's keys and default_db apply — not exit 3.
func TestConfigShow_SameHostInAnotherSpellingPairs(t *testing.T) {
	isolateConfigEnv(t)
	writeRawConfig(t, otherInstanceConfig)
	t.Setenv(config.EnvURL, "https://PROD.example:443/")

	stdout, stderr, err := executeMbx(t, "config", "show")
	if err != nil {
		t.Fatalf("the same host in another spelling must pair with the project: %v\n%s", err, stderr)
	}
	for field, want := range map[string]string{
		"api_key_source":       "project:production",
		"write_api_key_source": "project:production",
		"has_write_key":        "true",
		"default_db":           "5",
	} {
		if got := gjson.Get(stdout, field).String(); got != want {
			t.Errorf("%s = %q, want %q\n%s", field, got, want, stdout)
		}
	}
	if gjson.Get(stdout, "warnings").Exists() {
		t.Errorf("no warnings expected: %s", stdout)
	}

	// Another port really is another endpoint: the read-key check still fails.
	t.Setenv(config.EnvURL, "https://prod.example:8443")
	_, stderr, err = executeMbx(t, "config", "show")
	if err == nil || exitCodeOf(err) != 3 {
		t.Fatalf("expected the pairing failure (exit 3) for another port, got %v", err)
	}
	if lines := envelopeLines(stderr); len(lines) != 1 || gjson.Get(lines[0], "error.kind").String() != "config_error" {
		t.Errorf("expected one config_error envelope, got: %q", lines)
	}
}
