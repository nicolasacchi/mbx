package commands

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nicolasacchi/mbx/internal/client"
	"github.com/nicolasacchi/mbx/internal/config"
)

// resetDBListCacheForTest clears the per-process live-DB-list cache
// (dbalias.go's sync.Once) so tests don't leak state into each other.
func resetDBListCacheForTest() {
	dbListOnce = sync.Once{}
	dbListCache = nil
	dbListErr = nil
}

// writeTestConfig points XDG_CONFIG_HOME at a temp dir holding body as
// mbx/config.toml ("" = no file), so tests never read the developer's config.
func writeTestConfig(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	if body == "" {
		return
	}
	if err := os.MkdirAll(filepath.Join(dir, "mbx"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mbx", "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// dbFixture is a synthetic GET /api/database listing: the alias targets plus
// near-miss decoys (same engine, similar name) that must NOT match.
var dbFixture = []dbEntry{
	{ID: 15, Name: "Events Archive", Engine: "clickhouse"},
	{ID: 14, Name: "Events", Engine: "clickhouse"},
	{ID: 16, Name: "Application DB", Engine: "postgres"},
	{ID: 13, Name: "Warehouse Replica", Engine: "mysql"},
	{ID: 4, Name: "Shop Replica Archive", Engine: "mysql"},
	{ID: 2, Name: "Shop Replica", Engine: "mysql"},
	{ID: 50, Name: "Twin", Engine: "mysql"},
	{ID: 51, Name: "twin", Engine: "postgres"},
}

func TestMatchDB(t *testing.T) {
	configured := map[string]config.Database{
		"prod":      {Name: "shop replica", Engine: "MySQL"},
		"warehouse": {Name: "Warehouse Replica"},
		"wrong":     {Name: "Shop Replica", Engine: "postgres"},
		"gone":      {Name: "Retired Replica"},
		"twin-pg":   {Name: "Twin", Engine: "postgres"},
		"twins":     {Name: "Twin"},
	}
	cases := []struct {
		name       string
		value      string
		configured map[string]config.Database
		wantID     int
		wantErr    string
	}{
		{"configured, case-insensitive", "PROD", configured, 2, ""},
		{"configured without engine", "warehouse", configured, 13, ""},
		{"configured engine mismatch", "wrong", configured, 0, "not found"},
		{"configured target retired", "gone", configured, 0, "Retired Replica"},
		{"engine settles a duplicate name", "twin-pg", configured, 51, ""},
		{"ambiguous configured name", "twins", configured, 0, "ambiguous"},
		{"live name without configuration", "shop replica", nil, 2, ""},
		{"live name is exact, not a prefix", "shop", nil, 0, "not found"},
		{"ambiguous live name", "Twin", nil, 0, "ambiguous"},
		{"configured alias does not fall back to a live name", "twin", map[string]config.Database{"twin": {Name: "Retired Replica"}}, 0, "not found"},
		{"unconfigured prod names the config block", "prod", nil, 0, "[databases.prod]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := matchDB(tc.value, tc.configured, dbFixture)
			if tc.wantErr == "" {
				if err != nil || got.ID != tc.wantID {
					t.Fatalf("got id=%d err=%v, want id=%d", got.ID, err, tc.wantID)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected an error, got id=%d", got.ID)
			}
			for _, want := range []string{tc.wantErr, "2=Shop Replica(mysql)"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error lacks %q: %v", want, err)
				}
			}
		})
	}
}

const prodConfig = "[databases.prod]\nname = \"Shop Replica\"\nengine = \"mysql\"\n"

func newDBListServer(t *testing.T, dbs []map[string]any) (*httptest.Server, *int) {
	t.Helper()
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		body, _ := json.Marshal(map[string]any{"data": dbs})
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestLiveDBList_ResolvesAndCachesPerProcess(t *testing.T) {
	resetDBListCacheForTest()
	writeTestConfig(t, prodConfig)
	srv, hits := newDBListServer(t, []map[string]any{
		{"id": 2, "name": "Shop Replica", "engine": "mysql"},
		{"id": 14, "name": "Events", "engine": "clickhouse"},
	})
	c := client.New(srv.URL, "k", "", false, 5*time.Second)

	entry, err := resolveDBNameLive(c, "prod")
	if err != nil {
		t.Fatalf("resolveDBNameLive: %v", err)
	}
	if entry.ID != 2 {
		t.Errorf("id = %d, want 2", entry.ID)
	}
	// A second resolution in the same process must reuse the cached listing.
	if _, err := resolveDBNameLive(c, "events"); err != nil {
		t.Fatalf("second resolveDBNameLive: %v", err)
	}
	if *hits != 1 {
		t.Errorf("expected exactly 1 GET /api/database (cached per-invocation), got %d", *hits)
	}
}

// A config file that cannot be used must stop a named lookup before any
// request: falling back to live names could pick a database nobody meant.
func TestResolveDBNameLive_BadConfigFailsClosed(t *testing.T) {
	for _, body := range []string{
		"[databases.prod\n",
		"[databases.prod]\nengine = \"mysql\"\n",
		"[databases.prod]\nname = \"A\"\n[databases.PROD]\nname = \"B\"\n",
	} {
		resetDBListCacheForTest()
		writeTestConfig(t, body)
		srv, hits := newDBListServer(t, []map[string]any{{"id": 2, "name": "prod", "engine": "mysql"}})
		c := client.New(srv.URL, "k", "", false, 5*time.Second)
		if e, err := resolveDBNameLive(c, "prod"); err == nil {
			t.Errorf("config %q: expected an error, got %+v", body, e)
		}
		if *hits != 0 {
			t.Errorf("config %q: expected no request, got %d", body, *hits)
		}
	}
}

func TestResolveDBValue(t *testing.T) {
	resetDBListCacheForTest()
	writeTestConfig(t, prodConfig)
	srv, _ := newDBListServer(t, []map[string]any{
		{"id": 2, "name": "Shop Replica", "engine": "mysql"},
	})
	c := client.New(srv.URL, "k", "", false, 5*time.Second)
	creds := &config.Credentials{DefaultDB: "2"}

	cases := []struct {
		raw      string
		wantID   int
		wantName string
	}{
		{"", 2, ""},  // unset -> default, no round trip, bare echo
		{"0", 2, ""}, // legacy "0 means default" spelling
		{"7", 7, ""}, // numeric -> bare, no round trip needed
		{"prod", 2, "Shop Replica"},
	}
	for _, tc := range cases {
		id, name, err := resolveDBValue(c, creds, tc.raw)
		if err != nil {
			t.Errorf("raw=%q: unexpected error: %v", tc.raw, err)
			continue
		}
		if id != tc.wantID {
			t.Errorf("raw=%q: id = %d, want %d", tc.raw, id, tc.wantID)
		}
		if name != tc.wantName {
			t.Errorf("raw=%q: name = %q, want %q", tc.raw, name, tc.wantName)
		}
	}
}

func TestResolveDBValue_UnknownAliasErrors(t *testing.T) {
	resetDBListCacheForTest()
	writeTestConfig(t, prodConfig)
	srv, _ := newDBListServer(t, []map[string]any{
		{"id": 2, "name": "Shop Replica", "engine": "mysql"},
	})
	c := client.New(srv.URL, "k", "", false, 5*time.Second)
	creds := &config.Credentials{DefaultDB: "2"}

	if _, _, err := resolveDBValue(c, creds, "nosuchdb"); err == nil {
		t.Fatal("expected an error for an unresolvable --database value")
	}
}
