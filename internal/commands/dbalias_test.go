package commands

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

// dbFixture is a synthetic GET /api/database listing for alias-matcher
// tests. Each built-in alias has exactly one target; the rest are near-miss
// decoys (same engine, similar name) that the anchored patterns must NOT
// match.
var dbFixture = []dbEntry{
	{ID: 31, Name: "ClickHouse Analytics", Engine: "clickhouse"},
	{ID: 60, Name: "Metabase Internal DB", Engine: "postgres"},
	{ID: 61, Name: "Metabase Internal DB copy", Engine: "postgres"},
	{ID: 30, Name: "Operations Example Replica", Engine: "mysql"},
	{ID: 2, Name: "Production Example Replica", Engine: "mysql"},
	{ID: 4, Name: "Production Archive", Engine: "mysql"},
	{ID: 5, Name: "Production Example Replica", Engine: "postgres"}, // right name, wrong engine
	{ID: 6, Name: "Staging Replica", Engine: "mysql"},
	{ID: 3, Name: "Testing Replica", Engine: "mysql"},
	{ID: 100, Name: "CMS DEV", Engine: "mysql"},
	{ID: 101, Name: "CMS PROD", Engine: "mysql"},
	{ID: 102, Name: "Reproduction Replica", Engine: "mysql"},
}

// builtinAliasSet is the alias table with no project profile.
func builtinAliasSet(t *testing.T) *dbAliasSet {
	t.Helper()
	set, err := newDBAliasSet(nil)
	if err != nil {
		t.Fatalf("newDBAliasSet(nil): %v", err)
	}
	return set
}

// wantValidation asserts err is a validation-typed error (kind "validation",
// exit 3) — what every alias-resolution failure the user can fix must be.
func wantValidation(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	var ve *validationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected a *validationError, got %T: %v", err, err)
	}
	if got := exitCodeOf(err); got != 3 {
		t.Errorf("exit code = %d, want 3", got)
	}
	if env := buildErrorEnvelope(err); env.Kind != "validation" {
		t.Errorf("envelope kind = %q, want validation", env.Kind)
	}
}

func TestMatchDBAlias(t *testing.T) {
	set := builtinAliasSet(t)
	cases := []struct {
		alias   string
		wantID  int
		wantErr bool
	}{
		{"prod", 2, false},
		{"PROD", 2, false}, // alias name matching is case-insensitive
		{"clickhouse", 31, false},
		{"ops", 30, false},
		{"internal", 60, false},
		{"nope", 0, true},
	}
	for _, tc := range cases {
		got, err := set.match(tc.alias, dbFixture)
		if (err != nil) != tc.wantErr {
			t.Errorf("%q: err=%v wantErr=%v", tc.alias, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && got.ID != tc.wantID {
			t.Errorf("%q: got id=%d want %d", tc.alias, got.ID, tc.wantID)
		}
	}
}

// TestMatchDBAlias_BuiltinsAreGeneric pins that the built-in patterns carry
// no instance-specific name: any "Production <x> Replica" / "Operations <x>
// Replica" MySQL database, any ClickHouse database named "ClickHouse …", and
// Metabase's own "Metabase Internal DB" resolve — which also keeps an
// instance that was matched by the old, name-specific patterns working.
func TestMatchDBAlias_BuiltinsAreGeneric(t *testing.T) {
	set := builtinAliasSet(t)
	cases := []struct {
		alias string
		db    dbEntry
		want  bool
	}{
		{"prod", dbEntry{ID: 1, Name: "Production Acme Replica", Engine: "mysql"}, true},
		{"prod", dbEntry{ID: 1, Name: "production acme eu replica", Engine: "mysql"}, true},
		{"prod", dbEntry{ID: 1, Name: "Production Replica", Engine: "mysql"}, true},
		{"prod", dbEntry{ID: 1, Name: "Production Acme Replica 2", Engine: "mysql"}, false},
		{"prod", dbEntry{ID: 1, Name: "Productionized Replica", Engine: "mysql"}, false},
		{"prod", dbEntry{ID: 1, Name: "Production Acme Replica", Engine: "postgres"}, false},
		{"ops", dbEntry{ID: 1, Name: "Operations Acme Replica", Engine: "mysql"}, true},
		{"ops", dbEntry{ID: 1, Name: "Production Acme Replica", Engine: "mysql"}, false},
		{"clickhouse", dbEntry{ID: 1, Name: "ClickHouse Analytics", Engine: "clickhouse"}, true},
		{"clickhouse", dbEntry{ID: 1, Name: "Clickhouse Analytics Historic", Engine: "clickhouse"}, false},
		{"clickhouse", dbEntry{ID: 1, Name: "Events", Engine: "clickhouse"}, false},
		{"clickhouse", dbEntry{ID: 1, Name: "ClickHouse Analytics", Engine: "mysql"}, false},
		{"internal", dbEntry{ID: 1, Name: "Metabase Internal DB", Engine: "postgres"}, true},
		{"internal", dbEntry{ID: 1, Name: "Metabase Internal DB", Engine: "h2"}, false},
	}
	for _, tc := range cases {
		got, err := set.match(tc.alias, []dbEntry{tc.db})
		if (err == nil) != tc.want {
			t.Errorf("%s vs %+v: err=%v, want match=%v", tc.alias, tc.db, err, tc.want)
			continue
		}
		if tc.want && got != tc.db {
			t.Errorf("%s: got %+v, want %+v", tc.alias, got, tc.db)
		}
	}
}

// TestMatchDBAlias_AmbiguousFailsClosed pins the price of generic patterns:
// when more than one live database matches an alias, resolution errors —
// listing the matches and both ways out — instead of picking one.
func TestMatchDBAlias_AmbiguousFailsClosed(t *testing.T) {
	dbs := []dbEntry{
		{ID: 2, Name: "Production Acme Replica", Engine: "mysql"},
		{ID: 9, Name: "Production Acme EU Replica", Engine: "mysql"},
		{ID: 7, Name: "Staging Replica", Engine: "mysql"},
	}
	_, err := builtinAliasSet(t).match("prod", dbs)
	wantValidation(t, err)
	for _, want := range []string{
		"ambiguous",
		"2=Production Acme Replica(mysql)",
		"9=Production Acme EU Replica(mysql)",
		"numeric id",
		"[projects.<name>.db_aliases.prod]",
		"config.toml",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("ambiguity error should mention %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "Staging Replica") {
		t.Errorf("ambiguity error must list only the matches: %v", err)
	}

	// With a project selected, the message names the real config section.
	set, err := newDBAliasSet(&config.Credentials{ProjectName: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := set.match("prod", dbs); err == nil || !strings.Contains(err.Error(), "[projects.acme.db_aliases.prod]") {
		t.Errorf("expected the selected project's section in the message, got: %v", err)
	}
}

// TestMatchDBAlias_ConfiguredAliases pins the merge with the project's
// db_aliases: a configured alias with a built-in's name replaces it, any
// other name adds a new alias, an empty engine matches any engine and an
// empty name any name.
func TestMatchDBAlias_ConfiguredAliases(t *testing.T) {
	dbs := []dbEntry{
		{ID: 2, Name: "Production Acme Replica", Engine: "mysql"},
		{ID: 9, Name: "Production Acme EU Replica", Engine: "mysql"},
		{ID: 31, Name: "ClickHouse Analytics", Engine: "clickhouse"},
		{ID: 32, Name: "ClickHouse Analytics Historic", Engine: "clickhouse"},
		{ID: 40, Name: "Warehouse", Engine: "bigquery-cloud-sdk"},
		{ID: 41, Name: "Main App", Engine: "postgres"},
	}
	creds := &config.Credentials{DBAliases: map[string]config.DBAlias{
		"prod":       {Engine: "mysql", Name: "^production acme eu replica$"}, // overrides the built-in
		"ClickHouse": {Name: "^clickhouse analytics$"},                        // mixed-case key, no engine
		"warehouse":  {Engine: "bigquery-cloud-sdk"},                          // new alias, no name
		"app":        {Name: "main app"},                                      // new alias, no engine, unanchored
	}}
	set, err := newDBAliasSet(creds)
	if err != nil {
		t.Fatalf("newDBAliasSet: %v", err)
	}

	for alias, wantID := range map[string]int{
		"prod":       9,  // the built-in pattern alone would be ambiguous (2 and 9)
		"clickhouse": 31, // configured pattern has no engine; still resolves to the one exact name
		"warehouse":  40,
		"WAREHOUSE":  40,
		"app":        41,
	} {
		got, err := set.match(alias, dbs)
		if err != nil {
			t.Errorf("%q: unexpected error: %v", alias, err)
			continue
		}
		if got.ID != wantID {
			t.Errorf("%q: id = %d, want %d", alias, got.ID, wantID)
		}
	}

	// Sanity: without the profile the same listing is ambiguous for prod (the
	// built-in clickhouse pattern is the exact name, so it stays unambiguous).
	for _, alias := range []string{"prod"} {
		if _, err := builtinAliasSet(t).match(alias, dbs); err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Errorf("%q without the profile: expected an ambiguity error, got %v", alias, err)
		}
	}

	// Built-ins the profile does not mention are still there.
	if !set.has("ops") || !set.has("internal") {
		t.Error("configured aliases must add to the built-ins, not replace the set")
	}

	// A configured alias is held to the same fail-closed rule.
	creds.DBAliases["anych"] = config.DBAlias{Engine: "clickhouse"}
	set, err = newDBAliasSet(creds)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := set.match("anych", dbs); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("a configured alias matching two databases must be ambiguous, got %v", err)
	}
}

// TestMatchDBAlias_UnknownAliasListsKnownOnes pins the error message for a
// name that isn't in the known-alias set at all (distinct from a known
// alias with no live match — see TestMatchDBAlias_RetiredAlias): it lists
// the built-in names plus the configured ones, and is validation-typed.
func TestMatchDBAlias_UnknownAliasListsKnownOnes(t *testing.T) {
	_, err := builtinAliasSet(t).match("staging", dbFixture)
	wantValidation(t, err)
	for _, want := range []string{"prod", "clickhouse", "ops", "internal"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should list known aliases (missing %q): %v", want, err)
		}
	}

	set, err := newDBAliasSet(&config.Credentials{DBAliases: map[string]config.DBAlias{
		"warehouse": {Engine: "bigquery-cloud-sdk"},
		"prod":      {Engine: "mysql"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = set.match("staging", dbFixture)
	wantValidation(t, err)
	if !strings.Contains(err.Error(), "known aliases: prod, clickhouse, ops, internal, warehouse;") {
		t.Errorf("error should list built-in then configured names, each once: %v", err)
	}
}

// TestMatchDBAlias_RetiredAlias pins the "fail closed" contract central to
// W3: when a known alias's target DB is gone from the live listing (e.g. a
// retired ClickHouse DB), matching must error — never fall back to a
// guessed/stale id.
func TestMatchDBAlias_RetiredAlias(t *testing.T) {
	withoutClickhouse := make([]dbEntry, 0, len(dbFixture))
	for _, d := range dbFixture {
		if d.Engine == "clickhouse" {
			continue
		}
		withoutClickhouse = append(withoutClickhouse, d)
	}
	_, err := builtinAliasSet(t).match("clickhouse", withoutClickhouse)
	wantValidation(t, err)
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("error should say 'not found': %v", err)
	}
	if !strings.Contains(err.Error(), "mbx databases list") {
		t.Errorf("error should point at 'mbx databases list': %v", err)
	}
}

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
	srv, hits := newDBListServer(t, []map[string]any{
		{"id": 2, "name": "Production Example Replica", "engine": "mysql"},
		{"id": 31, "name": "ClickHouse Analytics", "engine": "clickhouse"},
	})
	c := client.New(srv.URL, "k", "", false, 5*time.Second)
	creds := &config.Credentials{DefaultDB: 2}

	entry, err := resolveDBAliasLive(c, creds, "prod")
	if err != nil {
		t.Fatalf("resolveDBAliasLive: %v", err)
	}
	if entry.ID != 2 || entry.Engine != "mysql" {
		t.Errorf("entry = %+v, want id 2 / mysql", entry)
	}
	// A second resolution in the same process must reuse the cached listing.
	if _, err := resolveDBAliasLive(c, creds, "clickhouse"); err != nil {
		t.Fatalf("second resolveDBAliasLive: %v", err)
	}
	if *hits != 1 {
		t.Errorf("expected exactly 1 GET /api/database (cached per-invocation), got %d", *hits)
	}
}

// TestResolveDBAliasLive_UnknownAliasNeverHitsNetwork pins the review fix:
// an alias name that isn't in the known set at all must be rejected before
// any GET /api/database round-trip — otherwise a plain typo, hit while
// Metabase happens to be unreachable, gets misreported as a network/fetch
// error instead of the real "unknown alias" problem. A configured alias is
// part of the known set.
func TestResolveDBAliasLive_UnknownAliasNeverHitsNetwork(t *testing.T) {
	resetDBListCacheForTest()
	srv, hits := newDBListServer(t, []map[string]any{
		{"id": 2, "name": "Production Example Replica", "engine": "mysql"},
		{"id": 40, "name": "Warehouse", "engine": "bigquery-cloud-sdk"},
	})
	c := client.New(srv.URL, "k", "", false, 5*time.Second)
	creds := &config.Credentials{DefaultDB: 2, DBAliases: map[string]config.DBAlias{
		"warehouse": {Engine: "bigquery-cloud-sdk"},
	}}

	_, err := resolveDBAliasLive(c, creds, "nosuchdb")
	wantValidation(t, err)
	if !strings.Contains(err.Error(), "unknown --database value") {
		t.Errorf("expected the unknown-alias message, got: %v", err)
	}
	if !strings.Contains(err.Error(), "warehouse") {
		t.Errorf("the unknown-alias message should list the configured alias too: %v", err)
	}
	if *hits != 0 {
		t.Errorf("expected 0 GET /api/database calls for an unrecognized alias, got %d", *hits)
	}

	entry, err := resolveDBAliasLive(c, creds, "warehouse")
	if err != nil {
		t.Fatalf("configured alias: %v", err)
	}
	if entry.ID != 40 {
		t.Errorf("configured alias resolved to %d, want 40", entry.ID)
	}
}

// TestResolveDBAliasLive_NotFoundListsLiveDBs pins the retired-alias error
// path end-to-end through the live (httptest) resolution function, not just
// the pure matcher.
func TestResolveDBAliasLive_NotFoundListsLiveDBs(t *testing.T) {
	resetDBListCacheForTest()
	srv, _ := newDBListServer(t, []map[string]any{
		{"id": 2, "name": "Production Example Replica", "engine": "mysql"},
	})
	c := client.New(srv.URL, "k", "", false, 5*time.Second)

	_, err := resolveDBAliasLive(c, &config.Credentials{DefaultDB: 2}, "clickhouse")
	wantValidation(t, err)
	if !strings.Contains(err.Error(), "Production Example Replica") {
		t.Errorf("error should list the live DBs: %v", err)
	}
}

// TestQuery_AmbiguousAliasSendsNoQuery drives the ambiguity rule through the
// CLI: `mbx query --database prod` against an instance with two matching
// databases must fail with a validation error and never POST the query.
func TestQuery_AmbiguousAliasSendsNoQuery(t *testing.T) {
	var mu sync.Mutex
	var posts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			mu.Lock()
			posts++
			mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"data":[
			{"id":2,"name":"Production Acme Replica","engine":"mysql"},
			{"id":9,"name":"Production Acme EU Replica","engine":"mysql"}]}`))
	}))
	defer srv.Close()

	stdout, stderr, err := runMbx(t, "query", "SELECT 1", "--database", "prod", "--url", srv.URL, "--api-key", "k")
	wantValidation(t, err)
	if stdout != "" {
		t.Errorf("nothing may be printed to stdout, got %q", stdout)
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("expected the ambiguity error, got: %v", err)
	}
	if lines := envelopeLines(stderr); len(lines) != 1 || !strings.Contains(lines[0], `"kind":"validation"`) {
		t.Errorf("expected one validation envelope, got: %q", lines)
	}
	mu.Lock()
	defer mu.Unlock()
	if posts != 0 {
		t.Errorf("an ambiguous alias must not run the query, got %d POSTs", posts)
	}
}

// TestQuery_ConfiguredAliasFromProject drives a project's db_aliases through
// the CLI: the configured pattern pins an alias the built-in would find
// ambiguous, and adds one the built-ins do not know.
func TestQuery_ConfiguredAliasFromProject(t *testing.T) {
	var mu sync.Mutex
	var queried []int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body struct {
				Database int64 `json:"database"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			queried = append(queried, body.Database)
			mu.Unlock()
			_, _ = w.Write([]byte(datasetBody(1)))
			return
		}
		_, _ = w.Write([]byte(`{"data":[
			{"id":2,"name":"Production Acme Replica","engine":"mysql"},
			{"id":9,"name":"Production Acme EU Replica","engine":"mysql"},
			{"id":40,"name":"Warehouse","engine":"bigquery-cloud-sdk"}]}`))
	}))
	defer srv.Close()

	isolateConfigEnv(t)
	writeRawConfig(t, `
default_project = "acme"

[projects.acme]
url = "`+srv.URL+`"
api_key = "k"

[projects.acme.db_aliases.prod]
engine = "mysql"
name   = "^production acme replica$"

[projects.acme.db_aliases.warehouse]
engine = "bigquery-cloud-sdk"
`)

	for alias, wantDB := range map[string]int64{"prod": 2, "warehouse": 40} {
		mu.Lock()
		queried = nil
		mu.Unlock()
		_, stderr, err := executeMbx(t, "query", "SELECT 1", "--database", alias)
		if err != nil {
			t.Fatalf("--database %s: %v", alias, err)
		}
		mu.Lock()
		got := append([]int64(nil), queried...)
		mu.Unlock()
		if len(got) != 1 || got[0] != wantDB {
			t.Errorf("--database %s queried %v, want [%d]", alias, got, wantDB)
		}
		if !strings.Contains(stderr, "database: ") {
			t.Errorf("--database %s: expected the resolved database echoed on stderr, got %q", alias, stderr)
		}
	}
}

func TestResolveDBValue(t *testing.T) {
	resetDBListCacheForTest()
	srv, _ := newDBListServer(t, []map[string]any{
		{"id": 2, "name": "Production Example Replica", "engine": "mysql"},
	})
	c := client.New(srv.URL, "k", "", false, 5*time.Second)
	creds := &config.Credentials{DefaultDB: 2}

	cases := []struct {
		raw      string
		wantID   int
		wantName string
	}{
		{"", 2, ""},  // unset -> default, no round trip, bare echo
		{"0", 2, ""}, // legacy "0 means default" spelling
		{"7", 7, ""}, // numeric -> bare, no round trip needed
		{"prod", 2, "Production Example Replica"},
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
	srv, _ := newDBListServer(t, []map[string]any{
		{"id": 2, "name": "Production Example Replica", "engine": "mysql"},
	})
	c := client.New(srv.URL, "k", "", false, 5*time.Second)
	creds := &config.Credentials{DefaultDB: 2}

	_, _, err := resolveDBValue(c, creds, "nosuchdb")
	wantValidation(t, err)
}
