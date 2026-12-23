package commands

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/nicolasacchi/mbx/internal/aliases"
	"github.com/nicolasacchi/mbx/internal/config"
)

const aliasSeedsFixture = `
[[seeds]]
alias = "orders-by-status"
search = "Orders per status"
`

// TestAliasesSync_ResolvesSeedsFromFile pins that seeds come from
// alias-seeds.toml, that the card endpoint wins over the search result, and
// that aliases outside the seed list survive.
func TestAliasesSync_ResolvesSeedsFromFile(t *testing.T) {
	isolateConfigEnv(t)
	writePrivateFile(t, aliasSeedsFileName, aliasSeedsFixture)
	store, err := aliases.Load()
	if err != nil {
		t.Fatal(err)
	}
	store.Set(aliases.Alias{Alias: "by-hand", CardID: 7})
	if err := aliases.Save(store); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/search" && r.URL.Query().Get("q") == "Orders per status":
			_, _ = w.Write([]byte(`{"data":[{"id":101,"name":"Orders per status","database_id":9}]}`))
		case r.URL.Path == "/api/card/101":
			_, _ = w.Write([]byte(`{"id":101,"name":"Orders per status","database_id":2}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	urlFlag, apiKeyFlag = srv.URL, "test-key" // restored by isolateConfigEnv

	captureStderr(t, func() {
		if err := aliasesSyncCmd.RunE(aliasesSyncCmd, nil); err != nil {
			t.Errorf("RunE: %v", err)
		}
	})
	store, err = aliases.Load()
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := store.Find("orders-by-status"); a.CardID != 101 || a.DatabaseID != 2 {
		t.Errorf("orders-by-status = %+v, want card 101 on DB 2", a)
	}
	if a, _ := store.Find("by-hand"); a.CardID != 7 {
		t.Errorf("by-hand = %+v, want card 7 preserved", a)
	}
}

// TestAliasesSync_NoSeeds pins that without seeds the command explains the
// setup and leaves aliases.toml alone. No credentials are configured, so it
// also proves no request is attempted.
func TestAliasesSync_NoSeeds(t *testing.T) {
	isolateConfigEnv(t)
	seedsPath, err := config.FilePath(aliasSeedsFileName)
	if err != nil {
		t.Fatal(err)
	}
	stderr := captureStderr(t, func() {
		if err := aliasesSyncCmd.RunE(aliasesSyncCmd, nil); err != nil {
			t.Errorf("RunE: %v", err)
		}
	})
	if !strings.Contains(stderr, seedsPath) || !strings.Contains(stderr, aliasSeedsExample) {
		t.Errorf("stderr must name %s and show a seed, got %q", seedsPath, stderr)
	}
	aliasesPath, err := aliases.Path()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(aliasesPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("aliases.toml must not be created, stat err = %v", err)
	}
}

func TestAliasesSync_InvalidSeeds(t *testing.T) {
	isolateConfigEnv(t)
	writePrivateFile(t, aliasSeedsFileName, "[[seeds]]\nalias = \"orders-by-status\"\n")
	assertValidationError(t, aliasesSyncCmd.RunE(aliasesSyncCmd, nil))
}
