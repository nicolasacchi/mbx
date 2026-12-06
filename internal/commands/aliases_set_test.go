package commands

// mbx aliases set — added alongside the W10a review fix so cards create's
// alias-save-failure recovery message ("run 'mbx aliases set ...' manually")
// names a real command rather than a hypothetical one. Local file write
// only, no network — round-trips through aliases.Load/Find like `aliases
// sync` does.
//
// Also pins --dry-run for both alias commands that write aliases.toml
// (`aliases set`, `aliases sync`): the write is a local file, not an HTTP
// request, so the client-level dry-run guard never sees it — each command
// has to skip the save itself.

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/nicolasacchi/mbx/internal/aliases"
)

func resetAliasesSetFlags(t *testing.T) {
	t.Helper()
	origCardID, origDBID, origName := aliasesSetCardID, aliasesSetDatabaseID, aliasesSetName
	origDryRun := dryRunFlag
	t.Cleanup(func() {
		aliasesSetCardID, aliasesSetDatabaseID, aliasesSetName = origCardID, origDBID, origName
		dryRunFlag = origDryRun
	})
}

// aliasesFilePath returns the isolated aliases.toml path and asserts it
// really is under the test's temp XDG_CONFIG_HOME — a guard against these
// tests ever touching the developer's real ~/.config/mbx/aliases.toml.
func aliasesFilePath(t *testing.T) string {
	t.Helper()
	path, err := aliases.Path()
	if err != nil {
		t.Fatalf("aliases.Path: %v", err)
	}
	if !strings.HasPrefix(path, os.Getenv("XDG_CONFIG_HOME")) || os.Getenv("XDG_CONFIG_HOME") == "" {
		t.Fatalf("aliases path %q is not under the test XDG_CONFIG_HOME", path)
	}
	return path
}

func TestAliasesSet_RoundTrips(t *testing.T) {
	resetAliasesSetFlags(t)
	isolateConfigEnv(t)

	aliasesSetCardID = 792
	aliasesSetDatabaseID = 2
	aliasesSetName = "mbx-smoke-w4-card3"

	if err := aliasesSetCmd.RunE(aliasesSetCmd, []string{"mbx-smoke-w4-card3"}); err != nil {
		t.Fatalf("RunE: %v", err)
	}

	store, err := aliases.Load()
	if err != nil {
		t.Fatalf("aliases.Load: %v", err)
	}
	a, ok := store.Find("mbx-smoke-w4-card3")
	if !ok {
		t.Fatal("expected the alias to be registered")
	}
	if a.CardID != 792 {
		t.Errorf("CardID = %d, want 792", a.CardID)
	}
	if a.DatabaseID != 2 {
		t.Errorf("DatabaseID = %d, want 2", a.DatabaseID)
	}
	if a.Name != "mbx-smoke-w4-card3" {
		t.Errorf("Name = %q, want mbx-smoke-w4-card3", a.Name)
	}
}

// TestAliasesSet_RequiresCardID pins that a missing/zero/negative --card-id
// is a typed validation error (kind "validation", exit 3), not a bare error
// that falls through to the generic exit 1 — and that nothing is written.
func TestAliasesSet_RequiresCardID(t *testing.T) {
	for _, id := range []int{0, -5} {
		resetAliasesSetFlags(t)
		isolateConfigEnv(t)

		aliasesSetCardID = id
		err := aliasesSetCmd.RunE(aliasesSetCmd, []string{"x"})
		if err == nil {
			t.Fatalf("--card-id %d: expected an error", id)
		}
		var ve *validationError
		if !errors.As(err, &ve) {
			t.Fatalf("--card-id %d: expected a *validationError, got %T: %v", id, err, err)
		}
		if ve.ExitCode() != 3 || ve.Kind() != "validation" {
			t.Errorf("--card-id %d: ExitCode/Kind = %d/%q, want 3/validation", id, ve.ExitCode(), ve.Kind())
		}
		if _, statErr := os.Stat(aliasesFilePath(t)); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("--card-id %d: aliases.toml must not be created on a validation error (stat err: %v)", id, statErr)
		}
	}
}

// TestAliasesSet_DryRun_DoesNotCreateFile pins the reported defect: `mbx
// aliases set demo --card-id 7 --dry-run` used to write aliases.toml. With
// --dry-run it must print what it would write (alias, card id, target path),
// return nil (exit 0), and leave the file absent.
func TestAliasesSet_DryRun_DoesNotCreateFile(t *testing.T) {
	resetAliasesSetFlags(t)
	isolateConfigEnv(t)
	path := aliasesFilePath(t)

	aliasesSetCardID = 7
	dryRunFlag = true

	var buf bytes.Buffer
	aliasesSetCmd.SetOut(&buf)
	defer aliasesSetCmd.SetOut(nil)

	if err := aliasesSetCmd.RunE(aliasesSetCmd, []string{"demo"}); err != nil {
		t.Fatalf("RunE with --dry-run: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("--dry-run must not create %s (stat err: %v)", path, err)
	}
	out := buf.String()
	for _, want := range []string{"--dry-run", `"demo"`, "card 7", path, "no changes made"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected the dry-run preview to contain %q, got: %q", want, out)
		}
	}
}

// TestAliasesSet_DryRun_LeavesExistingFileUnchanged covers the other half:
// an aliases.toml that already exists must come out byte-for-byte identical,
// both for a brand-new alias and for one that would replace an existing
// entry (where the preview names the card it would stop pointing at).
func TestAliasesSet_DryRun_LeavesExistingFileUnchanged(t *testing.T) {
	resetAliasesSetFlags(t)
	isolateConfigEnv(t)
	path := aliasesFilePath(t)

	// Seed the file through the real (non-dry-run) path.
	aliasesSetCardID, aliasesSetDatabaseID, aliasesSetName = 53, 2, "seeded"
	if err := aliasesSetCmd.RunE(aliasesSetCmd, []string{"demo"}); err != nil {
		t.Fatalf("seeding RunE: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the non-dry-run set must have created %s: %v", path, err)
	}

	dryRunFlag = true
	var buf bytes.Buffer
	aliasesSetCmd.SetOut(&buf)
	defer aliasesSetCmd.SetOut(nil)

	for _, alias := range []string{"demo", "brand-new"} {
		aliasesSetCardID = 7
		if err := aliasesSetCmd.RunE(aliasesSetCmd, []string{alias}); err != nil {
			t.Fatalf("RunE %q with --dry-run: %v", alias, err)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if !bytes.Equal(before, after) {
			t.Errorf("--dry-run set %q changed aliases.toml:\nbefore:\n%s\nafter:\n%s", alias, before, after)
		}
	}
	if out := buf.String(); !strings.Contains(out, "card 53") {
		t.Errorf("expected the preview for an existing alias to name the card it replaces (53), got: %q", out)
	}

	store, err := aliases.Load()
	if err != nil {
		t.Fatalf("aliases.Load: %v", err)
	}
	if a, _ := store.Find("demo"); a.CardID != 53 {
		t.Errorf("demo -> card %d after a dry-run set, want it still at 53", a.CardID)
	}
	if _, ok := store.Find("brand-new"); ok {
		t.Error("--dry-run must not register the brand-new alias")
	}
}

// useTestAliasSeeds swaps the package seed list for a fixed two-entry one
// for the duration of a test, so the sync tests don't depend on which saved
// questions the built-in seed list happens to name.
func useTestAliasSeeds(t *testing.T) []aliasSeed {
	t.Helper()
	orig := aliasSeeds
	aliasSeeds = []aliasSeed{
		{Alias: "test-seed-one", Search: "Test Seed One"},
		{Alias: "test-seed-two", Search: "Test Seed Two"},
	}
	t.Cleanup(func() { aliasSeeds = orig })
	return aliasSeeds
}

// newAliasSyncServer answers `aliases sync`'s two read-only calls: every
// /api/search returns one card (id 500), /api/card/500 gives its
// authoritative database_id/name. Any non-GET request is recorded.
func newAliasSyncServer(t *testing.T) (*httptest.Server, func() (gets int, nonGets []string)) {
	t.Helper()
	var mu sync.Mutex
	var gets int
	var nonGets []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.Method == http.MethodGet {
			gets++
		} else {
			nonGets = append(nonGets, r.Method+" "+r.URL.Path)
		}
		mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/search":
			_, _ = w.Write([]byte(`{"data":[{"id":500,"name":"from search","database_id":9}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/card/500":
			_, _ = w.Write([]byte(`{"id":500,"name":"Authoritative Name","database_id":2}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() (int, []string) {
		mu.Lock()
		defer mu.Unlock()
		return gets, append([]string(nil), nonGets...)
	}
}

// TestAliasesSync_WritesWithoutDryRun is the control for the dry-run test
// below: the same server and seeds DO produce an aliases.toml when --dry-run
// isn't set.
func TestAliasesSync_WritesWithoutDryRun(t *testing.T) {
	resetAliasesSetFlags(t)
	isolateConfigEnv(t)
	path := aliasesFilePath(t)
	seeds := useTestAliasSeeds(t)
	srv, _ := newAliasSyncServer(t)
	urlFlag, apiKeyFlag = srv.URL, "test-key" // restored by isolateConfigEnv's cleanup
	dryRunFlag = false

	var runErr error
	captureStderr(t, func() { runErr = aliasesSyncCmd.RunE(aliasesSyncCmd, nil) })
	if runErr != nil {
		t.Fatalf("RunE: %v", runErr)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("aliases sync must write %s: %v", path, err)
	}
	store, err := aliases.Load()
	if err != nil {
		t.Fatalf("aliases.Load: %v", err)
	}
	for _, seed := range seeds {
		a, ok := store.Find(seed.Alias)
		if !ok {
			t.Errorf("seed alias %q missing after sync", seed.Alias)
			continue
		}
		if a.CardID != 500 || a.DatabaseID != 2 || a.Name != "Authoritative Name" {
			t.Errorf("alias %q = %+v, want card 500 / DB 2 / Authoritative Name", seed.Alias, a)
		}
	}
}

// TestAliasesSync_DryRun_SearchesButDoesNotWrite pins --dry-run for sync:
// the read-only searches still run (that's what makes the preview real),
// every seed's would-be resolution is printed, the command returns nil
// (exit 0) — and aliases.toml is neither created nor, when it already
// exists, modified.
func TestAliasesSync_DryRun_SearchesButDoesNotWrite(t *testing.T) {
	for _, preexisting := range []bool{false, true} {
		name := "no aliases.toml yet"
		if preexisting {
			name = "existing aliases.toml"
		}
		t.Run(name, func(t *testing.T) {
			resetAliasesSetFlags(t)
			isolateConfigEnv(t)
			path := aliasesFilePath(t)
			seeds := useTestAliasSeeds(t)
			srv, counts := newAliasSyncServer(t)
			urlFlag, apiKeyFlag = srv.URL, "test-key" // restored by isolateConfigEnv's cleanup

			var before []byte
			if preexisting {
				// A seed alias pointing somewhere else, plus a custom one.
				aliasesSetCardID = 53
				if err := aliasesSetCmd.RunE(aliasesSetCmd, []string{seeds[0].Alias}); err != nil {
					t.Fatalf("seeding RunE: %v", err)
				}
				aliasesSetCardID = 54
				if err := aliasesSetCmd.RunE(aliasesSetCmd, []string{"my-custom-alias"}); err != nil {
					t.Fatalf("seeding RunE: %v", err)
				}
				var err error
				if before, err = os.ReadFile(path); err != nil {
					t.Fatalf("read seeded %s: %v", path, err)
				}
			}

			dryRunFlag = true
			var buf bytes.Buffer
			aliasesSyncCmd.SetOut(&buf)
			defer aliasesSyncCmd.SetOut(nil)

			var runErr error
			captureStderr(t, func() { runErr = aliasesSyncCmd.RunE(aliasesSyncCmd, nil) })
			if runErr != nil {
				t.Fatalf("RunE with --dry-run: %v", runErr)
			}

			gets, nonGets := counts()
			if gets == 0 {
				t.Error("--dry-run sync must still run its read-only searches, saw no GETs")
			}
			if len(nonGets) != 0 {
				t.Errorf("--dry-run sync sent non-GET requests: %v", nonGets)
			}

			after, err := os.ReadFile(path)
			switch {
			case !preexisting && !errors.Is(err, os.ErrNotExist):
				t.Errorf("--dry-run sync must not create %s (read err: %v)", path, err)
			case preexisting && err != nil:
				t.Errorf("read %s: %v", path, err)
			case preexisting && !bytes.Equal(before, after):
				t.Errorf("--dry-run sync changed aliases.toml:\nbefore:\n%s\nafter:\n%s", before, after)
			}

			out := buf.String()
			for _, seed := range seeds {
				if !strings.Contains(out, `"`+seed.Alias+`"`) {
					t.Errorf("expected the preview to say what %q would resolve to, got: %q", seed.Alias, out)
				}
			}
			for _, want := range []string{"--dry-run", "card 500", path, "no changes made"} {
				if !strings.Contains(out, want) {
					t.Errorf("expected the dry-run preview to contain %q, got: %q", want, out)
				}
			}
			if preexisting && !strings.Contains(out, "currently card 53") {
				t.Errorf("expected the preview to name the card %q currently points at (53), got: %q", seeds[0].Alias, out)
			}
		})
	}
}
