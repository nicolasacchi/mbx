package commands

// `aliases sync` must tell "this seed matches no saved question" (a skip)
// apart from "the lookup itself failed" (an error). It used to swallow both:
// with a rejected key or an unreachable host it printed "0 updated, N
// skipped", rewrote aliases.toml and exited 0, with no error envelope.

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/aliases"
	"github.com/nicolasacchi/mbx/internal/client"
)

// seedAliasesFile writes an aliases.toml holding one custom alias and returns
// the file's bytes, so a test can assert a failed sync left it alone.
func seedAliasesFile(t *testing.T) []byte {
	t.Helper()
	store, err := aliases.Load()
	if err != nil {
		t.Fatalf("aliases.Load: %v", err)
	}
	store.Set(aliases.Alias{Alias: "my-custom-alias", CardID: 54, DatabaseID: 2, Name: "Custom"})
	if err := aliases.Save(store); err != nil {
		t.Fatalf("aliases.Save: %v", err)
	}
	b, err := os.ReadFile(aliasesFilePath(t))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestAliasesSync_LookupFailureFailsTheCommand: a server that rejects the key
// on every call. The command must fail with the client's typed error (kind
// auth_failed, exit 2), print one envelope, claim nothing was written — and
// write nothing, whether or not aliases.toml already exists.
func TestAliasesSync_LookupFailureFailsTheCommand(t *testing.T) {
	for _, preexisting := range []bool{false, true} {
		name := "no aliases.toml yet"
		if preexisting {
			name = "existing aliases.toml"
		}
		t.Run(name, func(t *testing.T) {
			isolateConfigEnv(t)
			useTestAliasSeeds(t)
			path := aliasesFilePath(t)
			var before []byte
			if preexisting {
				before = seedAliasesFile(t)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"message":"Unauthenticated"}`))
			}))
			defer srv.Close()

			stdout, stderr, err := executeMbx(t, "aliases", "sync", "--url", srv.URL, "--api-key", "bad-key")
			if err == nil {
				t.Fatalf("a sync whose every lookup was rejected must fail, got stderr: %q", stderr)
			}
			if got := exitCodeOf(err); got != 2 {
				t.Errorf("exit code = %d, want 2 (auth)", got)
			}
			var apiErr *client.APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
				t.Errorf("the client's typed error must survive, got %T: %v", err, err)
			}
			lines := envelopeLines(stderr)
			if len(lines) != 1 {
				t.Fatalf("expected exactly one envelope line, got %d: %q", len(lines), stderr)
			}
			if got := gjson.Get(lines[0], "error.kind").String(); got != "auth_failed" {
				t.Errorf("kind = %q, want auth_failed: %s", got, lines[0])
			}
			if msg := gjson.Get(lines[0], "error.message").String(); !strings.Contains(msg, "aliases sync") || !strings.Contains(msg, "search failed") {
				t.Errorf("message should say which step failed, got: %q", msg)
			}
			if strings.Contains(stderr, "wrote ") || strings.Contains(stderr, "skipped") || strings.Contains(stderr, "updated") {
				t.Errorf("a failed sync must not report a write or a summary: %q", stderr)
			}
			if stdout != "" {
				t.Errorf("nothing expected on stdout, got: %q", stdout)
			}

			after, readErr := os.ReadFile(path)
			switch {
			case !preexisting && !errors.Is(readErr, os.ErrNotExist):
				t.Errorf("a failed sync must not create %s (read err: %v)", path, readErr)
			case preexisting && readErr != nil:
				t.Errorf("read %s: %v", path, readErr)
			case preexisting && !bytes.Equal(before, after):
				t.Errorf("a failed sync changed aliases.toml:\nbefore:\n%s\nafter:\n%s", before, after)
			}
		})
	}
}

// TestAliasesSync_DryRun_LookupFailureFails: --dry-run changes what is
// written, not whether a failed lookup is an error.
func TestAliasesSync_DryRun_LookupFailureFails(t *testing.T) {
	isolateConfigEnv(t)
	useTestAliasSeeds(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	stdout, stderr, err := executeMbx(t, "aliases", "sync", "--dry-run", "--url", srv.URL, "--api-key", "bad-key")
	if err == nil {
		t.Fatalf("expected an error, got stdout %q stderr %q", stdout, stderr)
	}
	if got := exitCodeOf(err); got != 2 {
		t.Errorf("exit code = %d, want 2", got)
	}
	if strings.Contains(stdout, "would write") {
		t.Errorf("a failed --dry-run sync must not preview a write: %q", stdout)
	}
	if _, statErr := os.Stat(aliasesFilePath(t)); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("--dry-run must not create aliases.toml (stat err: %v)", statErr)
	}
}

// TestAliasesSync_OneFailedLookupSavesNothing: one seed resolves, the other's
// search hits a server error. Nothing is saved — not even the seed that
// resolved — and nothing is reported as synced.
func TestAliasesSync_OneFailedLookupSavesNothing(t *testing.T) {
	defer client.SetRetryTuningForTests(1, time.Millisecond)()
	isolateConfigEnv(t)
	seeds := useTestAliasSeeds(t)
	before := seedAliasesFile(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/search" && r.URL.Query().Get("q") == seeds[0].Search:
			_, _ = w.Write([]byte(`{"data":[{"id":500,"name":"from search","database_id":9}]}`))
		case r.URL.Path == "/api/card/500":
			_, _ = w.Write([]byte(`{"id":500,"name":"Authoritative Name","database_id":2}`))
		default: // the second seed's search
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	_, stderr, err := executeMbx(t, "aliases", "sync", "--url", srv.URL, "--api-key", "k")
	if err == nil {
		t.Fatalf("expected an error, got stderr: %q", stderr)
	}
	if got := exitCodeOf(err); got != 1 {
		t.Errorf("exit code = %d, want 1 (server error)", got)
	}
	lines := envelopeLines(stderr)
	if len(lines) != 1 || gjson.Get(lines[0], "error.kind").String() != "server_error" {
		t.Errorf("expected one server_error envelope, got: %q", lines)
	}
	if !strings.Contains(err.Error(), seeds[1].Alias) {
		t.Errorf("the error should name the seed that failed (%s): %v", seeds[1].Alias, err)
	}
	if strings.Contains(stderr, "card 500") {
		t.Errorf("the seed that resolved must not be reported as synced when nothing is saved: %q", stderr)
	}
	if after, _ := os.ReadFile(aliasesFilePath(t)); !bytes.Equal(before, after) {
		t.Errorf("a failed sync changed aliases.toml:\n%s", after)
	}
}

// TestAliasesSync_CardLookupFailureFails: the search works but the follow-up
// GET /api/card/:id is rejected. That is a failed lookup too — the alias is
// not saved with the search result's unverified database id.
func TestAliasesSync_CardLookupFailureFails(t *testing.T) {
	isolateConfigEnv(t)
	useTestAliasSeeds(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/search" {
			_, _ = w.Write([]byte(`{"data":[{"id":500,"name":"from search","database_id":9}]}`))
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	_, stderr, err := executeMbx(t, "aliases", "sync", "--url", srv.URL, "--api-key", "k")
	if err == nil {
		t.Fatalf("expected an error, got stderr: %q", stderr)
	}
	if got := exitCodeOf(err); got != 2 {
		t.Errorf("exit code = %d, want 2", got)
	}
	if !strings.Contains(err.Error(), "card 500 lookup failed") {
		t.Errorf("the error should say which step failed: %v", err)
	}
	if _, statErr := os.Stat(aliasesFilePath(t)); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("a failed sync must not create aliases.toml (stat err: %v)", statErr)
	}
}

// TestAliasesSync_NoMatchIsStillASkip is the other side: a search that works
// and matches nothing is not an error. The seed is skipped with a warning,
// the rest is saved, exit 0. So is a card the search returned but
// /api/card/:id no longer knows (404): the search result is kept.
func TestAliasesSync_NoMatchIsStillASkip(t *testing.T) {
	isolateConfigEnv(t)
	seeds := useTestAliasSeeds(t)
	seedAliasesFile(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/search" && r.URL.Query().Get("q") == seeds[0].Search:
			_, _ = w.Write([]byte(`{"data":[{"id":500,"name":"from search","database_id":9}]}`))
		case r.URL.Path == "/api/search":
			_, _ = w.Write([]byte(`{"data":[]}`))
		default: // /api/card/500: gone
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	_, stderr, err := executeMbx(t, "aliases", "sync", "--url", srv.URL, "--api-key", "k")
	if err != nil {
		t.Fatalf("a seed with no match is a skip, not a failure: %v\n%s", err, stderr)
	}
	if lines := envelopeLines(stderr); len(lines) != 0 {
		t.Errorf("no envelope expected: %q", lines)
	}
	for _, want := range []string{
		seeds[1].Alias + " — no match for",
		"1 updated, 1 skipped",
		"answered 404",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("expected %q on stderr, got: %q", want, stderr)
		}
	}
	store, err := aliases.Load()
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := store.Find(seeds[0].Alias); !ok || a.CardID != 500 || a.DatabaseID != 9 || a.Name != "from search" {
		t.Errorf("the resolved seed must be saved with the search result's values, got %+v (found=%v)", a, ok)
	}
	if _, ok := store.Find(seeds[1].Alias); ok {
		t.Errorf("the unmatched seed must not be saved")
	}
	if _, ok := store.Find("my-custom-alias"); !ok {
		t.Errorf("an alias outside the seed list must be preserved")
	}
}
