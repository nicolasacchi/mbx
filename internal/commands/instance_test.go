package commands

// Tests for behaviour that used to be hardcoded knowledge of one Metabase
// instance and is now resolved per invocation: the audit database
// (`activity recent`), the ClickHouse hint on `schema`, the alias seeds of
// `aliases sync` — plus the usage errors that are now validation-typed.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/aliases"
	"github.com/nicolasacchi/mbx/internal/client"
	"github.com/nicolasacchi/mbx/internal/config"
)

// instanceServer is a fake Metabase that serves a database listing and
// answers dataset queries, recording which database each query targeted and
// how often the listing was fetched.
type instanceServer struct {
	*httptest.Server
	mu         sync.Mutex
	listings   int
	queried    []int
	listStatus int    // non-zero: GET /api/database answers this status
	queryBody  string // "" = a successful one-row result
}

func newInstanceServer(t *testing.T, dbs string) *instanceServer {
	t.Helper()
	s := &instanceServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/database":
			s.listings++
			if s.listStatus != 0 {
				w.WriteHeader(s.listStatus)
				return
			}
			_, _ = w.Write([]byte(`{"data":` + dbs + `}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/dataset":
			var body struct {
				Database int `json:"database"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			s.queried = append(s.queried, body.Database)
			if s.queryBody != "" {
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(s.queryBody))
				return
			}
			_, _ = w.Write([]byte(datasetBody(1)))
		default:
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// counts returns the databases queried and the number of listing fetches
// since the last call, and resets both.
func (s *instanceServer) counts() (queried []int, listings int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	queried, listings = s.queried, s.listings
	s.queried, s.listings = nil, 0
	return queried, listings
}

const instanceDBs = `[
	{"id":2,"name":"Production Example Replica","engine":"mysql"},
	{"id":30,"name":"Operations Example Replica","engine":"mysql"},
	{"id":31,"name":"ClickHouse Analytics","engine":"clickhouse"},
	{"id":60,"name":"Metabase Internal DB","engine":"postgres"},
	{"id":61,"name":"App DB mirror","engine":"postgres"}]`

// TestActivityRecent_AuditDBResolutionOrder pins which database
// `activity recent` queries: an explicit --database, then the configured
// audit database (project audit_db or MBX_AUDIT_DB), then the live
// "internal" alias — and that the listing is only fetched when a step needs
// it.
func TestActivityRecent_AuditDBResolutionOrder(t *testing.T) {
	const withAuditDB = "audit_db = 65\n"
	const withInternalAlias = "\n[projects.acme.db_aliases.internal]\nengine = \"postgres\"\nname = \"^app db mirror$\"\n"
	cases := []struct {
		name         string
		project      string // extra lines for the [projects.acme] block; "-" = no config file
		env          string // MBX_AUDIT_DB
		args         []string
		wantDB       int
		wantListings int
		wantEcho     string
	}{
		{name: "--database beats everything", project: withAuditDB, env: "70", args: []string{"--database", "77"},
			wantDB: 77, wantEcho: "database: 77\n"},
		{name: "--database as a named alias", project: withAuditDB, args: []string{"--database", "ops"},
			wantDB: 30, wantListings: 1, wantEcho: "database: 30 (Operations Example Replica)\n"},
		{name: "MBX_AUDIT_DB", project: "-", env: "70", wantDB: 70, wantEcho: "database: 70\n"},
		{name: "project audit_db", project: withAuditDB, wantDB: 65, wantEcho: "database: 65\n"},
		{name: "MBX_AUDIT_DB beats the default project's audit_db", project: withAuditDB, env: "70", wantDB: 70},
		{name: "--database 0 is not an explicit database", project: withAuditDB, args: []string{"--database", "0"}, wantDB: 65},
		{name: "nothing configured: the live internal alias", project: "-",
			wantDB: 60, wantListings: 1, wantEcho: "database: 60 (Metabase Internal DB)\n"},
		{name: "nothing configured: a redefined internal alias", project: withInternalAlias,
			wantDB: 61, wantListings: 1, wantEcho: "database: 61 (App DB mirror)\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newInstanceServer(t, instanceDBs)
			isolateConfigEnv(t)
			t.Setenv(config.EnvAuditDB, tc.env)
			args := append([]string{"activity", "recent"}, tc.args...)
			if tc.project == "-" {
				args = append(args, "--url", srv.URL, "--api-key", "k")
			} else {
				writeRawConfig(t, "default_project = \"acme\"\n[projects.acme]\nurl = \""+srv.URL+"\"\napi_key = \"k\"\n"+tc.project)
			}

			_, stderr, err := executeMbx(t, args...)
			if err != nil {
				t.Fatalf("%v: %v", args, err)
			}
			queried, listings := srv.counts()
			if len(queried) != 1 || queried[0] != tc.wantDB {
				t.Errorf("queried %v, want [%d]", queried, tc.wantDB)
			}
			if listings != tc.wantListings {
				t.Errorf("GET /api/database fetched %d time(s), want %d", listings, tc.wantListings)
			}
			if tc.wantEcho != "" && !strings.Contains(stderr, tc.wantEcho) {
				t.Errorf("expected %q on stderr, got %q", tc.wantEcho, stderr)
			}
		})
	}
}

// TestActivityRecent_NoAuditDB pins the failure: with nothing configured and
// no live database matching "internal", the command sends no query and says
// how to name the audit database — as a validation error, not exit 1.
func TestActivityRecent_NoAuditDB(t *testing.T) {
	srv := newInstanceServer(t, `[{"id":2,"name":"Production Example Replica","engine":"mysql"}]`)

	stdout, stderr, err := runMbx(t, "activity", "recent", "--url", srv.URL, "--api-key", "k")
	wantValidation(t, err)
	if stdout != "" {
		t.Errorf("nothing may be printed to stdout, got %q", stdout)
	}
	for _, want := range []string{"audit_db", config.EnvAuditDB, "--database", "internal"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q: %v", want, err)
		}
	}
	if lines := envelopeLines(stderr); len(lines) != 1 || gjson.Get(lines[0], "error.kind").String() != "validation" {
		t.Errorf("expected one validation envelope, got %q", lines)
	}
	if queried, _ := srv.counts(); len(queried) != 0 {
		t.Errorf("no query may be sent without an audit database, got %v", queried)
	}
}

// TestActivityRecent_ListingFailureIsNotAConfigProblem pins that a failure to
// fetch the live listing (needed only for the "internal" fallback) keeps its
// own kind instead of being reported as "set audit_db".
func TestActivityRecent_ListingFailureIsNotAConfigProblem(t *testing.T) {
	srv := newInstanceServer(t, instanceDBs)
	srv.listStatus = http.StatusForbidden

	_, _, err := runMbx(t, "activity", "recent", "--url", srv.URL, "--api-key", "k")
	if err == nil {
		t.Fatal("expected an error")
	}
	var ve *validationError
	if errors.As(err, &ve) {
		t.Fatalf("a failed listing fetch must not be a validation error: %v", err)
	}
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
		t.Fatalf("expected the listing's *client.APIError (403), got %T: %v", err, err)
	}
	if got := exitCodeOf(err); got != 2 {
		t.Errorf("exit code = %d, want 2", got)
	}
}

// TestSchema_ClickHouseHintOnFailure pins the replacement for the hardcoded
// ClickHouse database ids: when the INFORMATION_SCHEMA query fails and the
// target database's engine is clickhouse, the error carries a hint pointing
// at the table-metadata commands. The engine comes for free from alias
// resolution, or from one best-effort listing fetch for a numeric id — and
// never costs a request when the query succeeds.
func TestSchema_ClickHouseHintOnFailure(t *testing.T) {
	const failed = `{"status":"failed","error":"Unknown identifier COLUMN_KEY","error_type":"invalid-query"}`
	cases := []struct {
		name         string
		database     string
		queryBody    string
		wantErr      bool
		wantHint     bool
		wantDB       int
		wantListings int
	}{
		{name: "named alias, query fails", database: "clickhouse", queryBody: failed, wantErr: true, wantHint: true, wantDB: 31, wantListings: 1},
		{name: "numeric id, query fails", database: "31", queryBody: failed, wantErr: true, wantHint: true, wantDB: 31, wantListings: 1},
		{name: "numeric id of a mysql database, query fails", database: "2", queryBody: failed, wantErr: true, wantDB: 2, wantListings: 1},
		{name: "unknown numeric id, query fails", database: "999", queryBody: failed, wantErr: true, wantDB: 999, wantListings: 1},
		{name: "numeric id, query succeeds: no extra request", database: "31", wantDB: 31},
		{name: "default database, query succeeds: no extra request", database: "", wantDB: 2},
		{name: "named alias, query succeeds: only the alias lookup", database: "clickhouse", wantDB: 31, wantListings: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newInstanceServer(t, instanceDBs)
			srv.queryBody = tc.queryBody
			args := []string{"schema", "events", "--url", srv.URL, "--api-key", "k"}
			if tc.database != "" {
				args = append(args, "--database", tc.database)
			}

			stdout, stderr, err := runMbx(t, args...)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			queried, listings := srv.counts()
			if len(queried) != 1 || queried[0] != tc.wantDB {
				t.Errorf("queried %v, want [%d]", queried, tc.wantDB)
			}
			if listings != tc.wantListings {
				t.Errorf("GET /api/database fetched %d time(s), want %d", listings, tc.wantListings)
			}
			if !tc.wantErr {
				if !strings.Contains(stdout, "columns") {
					t.Errorf("expected the simplified result on stdout, got %q", stdout)
				}
				return
			}

			lines := envelopeLines(stderr)
			if len(lines) != 1 {
				t.Fatalf("expected one envelope, got %q", lines)
			}
			hint := gjson.Get(lines[0], "error.hint").String()
			if !tc.wantHint {
				if strings.Contains(hint, "ClickHouse") || strings.Contains(err.Error(), "ClickHouse") {
					t.Errorf("no ClickHouse hint expected for this database, got hint %q / error %v", hint, err)
				}
				return
			}
			for _, want := range []string{"ClickHouse", "mbx tables list --database 31", "mbx tables get"} {
				if !strings.Contains(hint, want) {
					t.Errorf("envelope hint should mention %q, got %q", want, hint)
				}
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error line should mention %q, got %v", want, err)
				}
			}
			var qe *queryError
			if !errors.As(err, &qe) {
				t.Errorf("the hint must not hide the *queryError, got %T", err)
			}
			if got := exitCodeOf(err); got != 3 {
				t.Errorf("exit code = %d, want 3 (invalid query)", got)
			}
		})
	}
}

// TestSchema_AuthFailureSkipsEngineLookup pins that the best-effort engine
// lookup is not attempted for a failure the engine cannot explain: an auth
// error on the query must not trigger a second request.
func TestSchema_AuthFailureSkipsEngineLookup(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	_, _, err := runMbx(t, "schema", "events", "--database", "31", "--url", srv.URL, "--api-key", "k")
	if got := exitCodeOf(err); err == nil || got != 2 {
		t.Fatalf("expected an auth failure (exit 2), got %v (exit %d)", err, got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 1 || paths[0] != "POST /api/dataset" {
		t.Errorf("expected only the query itself, got %v", paths)
	}
}

// TestSchema_GotchaNoteFollowsTheTable pins the stderr note on
// `mbx schema <table>`: it is driven by the effective gotcha table for the
// resolved database, not by a hardcoded database id and table name.
func TestSchema_GotchaNoteFollowsTheTable(t *testing.T) {
	srv := newInstanceServer(t, instanceDBs)
	resetGotchaProfile(t)
	cases := []struct {
		args     []string
		wantNote string // "" = no note
	}{
		{[]string{"schema", "ordini"}, "note: ordini on DB 2 has curated gotchas for: stato, totale_ordine — run 'mbx schema --gotchas ordini'"},
		{[]string{"schema", "coupons"}, "note: coupons on DB 2 has curated gotchas for: status"},
		{[]string{"schema", "ordini", "--database", "30"}, ""},
		{[]string{"schema", "users"}, ""},
	}
	for _, tc := range cases {
		_, stderr, err := runMbx(t, append(tc.args, "--url", srv.URL, "--api-key", "k")...)
		if err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if tc.wantNote == "" {
			if strings.Contains(stderr, "note:") {
				t.Errorf("%v: expected no note, got %q", tc.args, stderr)
			}
			continue
		}
		if !strings.Contains(stderr, tc.wantNote) {
			t.Errorf("%v: expected %q on stderr, got %q", tc.args, tc.wantNote, stderr)
		}
	}
}

// TestUsageErrors_AreValidation pins that a bad invocation — a malformed or
// unknown flag, the wrong number of positional arguments, an unknown command,
// an unparsable --timeout — is a validation error (kind "validation", exit
// 3) carrying cobra's own message, and never reaches the network.
func TestUsageErrors_AreValidation(t *testing.T) {
	srv := failIfCalled(t)
	defer srv.Close()
	creds := []string{"--url", srv.URL, "--api-key", "k"}
	cases := []struct {
		name    string
		args    []string
		wantMsg string
	}{
		{"missing positional argument", []string{"query"}, "accepts 1 arg(s), received 0"},
		{"too many positional arguments", []string{"query", "SELECT 1", "SELECT 2"}, "accepts 1 arg(s), received 2"},
		{"missing id", []string{"databases", "get"}, "accepts 1 arg(s), received 0"},
		{"too many for an optional argument", []string{"schema", "a", "b"}, "accepts at most 1 arg(s), received 2"},
		{"missing both add-card arguments", []string{"dashboards", "add-card", "1"}, "accepts 2 arg(s), received 1"},
		{"flag value of the wrong type", []string{"query", "SELECT 1", "--rows", "many"}, `invalid argument "many" for "--rows" flag`},
		{"unknown flag", []string{"query", "SELECT 1", "--no-such-flag"}, "unknown flag: --no-such-flag"},
		{"flag missing its value", []string{"query", "SELECT 1", "--database"}, "flag needs an argument: --database"},
		{"unknown command", []string{"no-such-command"}, `unknown command "no-such-command" for "mbx"`},
		{"unparsable --timeout", []string{"databases", "list", "--timeout", "soon"}, `invalid --timeout "soon"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Credentials first, so a case ending in a value-less flag
			// really is missing its value.
			stdout, stderr, err := runMbx(t, append(append([]string{}, creds...), tc.args...)...)
			wantValidation(t, err)
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("error should keep the message %q, got: %v", tc.wantMsg, err)
			}
			if stdout != "" {
				t.Errorf("nothing may be printed to stdout, got %q", stdout)
			}
			lines := envelopeLines(stderr)
			if len(lines) != 1 || gjson.Get(lines[0], "error.kind").String() != "validation" {
				t.Errorf("expected one validation envelope, got %q", lines)
			}
		})
	}
}

// TestUsageErrors_TypedErrorsPassThrough pins that the wrappers only type
// what is untyped: an error that already carries an exit code is returned as
// is, and a nil stays nil.
func TestUsageErrors_TypedErrorsPassThrough(t *testing.T) {
	if asUsageError(nil) != nil {
		t.Error("asUsageError(nil) must be nil")
	}
	typed := &client.APIError{StatusCode: 404}
	if got := asUsageError(typed); got != error(typed) {
		t.Errorf("a typed error must pass through unchanged, got %T", got)
	}
	if got := typedUnknownCommand(typed); got != error(typed) {
		t.Errorf("a typed error must pass through unchanged, got %T", got)
	}
	plain := errors.New("boom")
	if got := typedUnknownCommand(plain); got != plain {
		t.Errorf("an unrelated untyped error must stay untyped, got %T", got)
	}
	if got := exitCodeOf(asUsageError(plain)); got != 3 {
		t.Errorf("an untyped usage error must exit 3, got %d", got)
	}
}

// TestAliasesSet_RejectsAliasWithoutASlug pins that an alias with nothing
// sluggable in it — which the store would file under the empty key, where no
// lookup can reach it — is rejected and nothing is written.
func TestAliasesSet_RejectsAliasWithoutASlug(t *testing.T) {
	for _, alias := range []string{"---", "!!", " ", "é"} {
		t.Run(alias, func(t *testing.T) {
			resetAliasesSetFlags(t)
			isolateConfigEnv(t)
			path := aliasesFilePath(t)

			// "--" so a name made of dashes reaches the command as an
			// argument instead of failing flag parsing.
			_, stderr, err := executeMbx(t, "aliases", "set", "--card-id", "5", "--", alias)
			wantValidation(t, err)
			if !strings.Contains(err.Error(), "invalid alias") {
				t.Errorf("expected the invalid-alias message, got: %v", err)
			}
			if lines := envelopeLines(stderr); len(lines) != 1 {
				t.Errorf("expected one envelope, got %q", lines)
			}
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Errorf("a rejected alias must not create %s (stat: %v)", path, statErr)
			}
		})
	}

	// A sluggable name still works and is stored under its slug.
	resetAliasesSetFlags(t)
	isolateConfigEnv(t)
	if _, _, err := executeMbx(t, "aliases", "set", "My Card", "--card-id", "5"); err != nil {
		t.Fatalf("aliases set: %v", err)
	}
	store, err := aliases.Load()
	if err != nil {
		t.Fatalf("aliases.Load: %v", err)
	}
	if a, ok := store.Find("my-card"); !ok || a.CardID != 5 {
		t.Errorf("expected my-card -> 5, got %+v (found=%v)", a, ok)
	}
}

// TestCardsCreate_RejectsAliasWithoutASlug pins the same rule on
// `cards create --alias`, where it matters more: it is checked before the
// card is created, since a create cannot be retried.
func TestCardsCreate_RejectsAliasWithoutASlug(t *testing.T) {
	srv := failIfCalled(t)
	defer srv.Close()
	resetCardsCreateFlags(t)

	_, _, err := runMbx(t, "cards", "create", "--name", "x", "--sql", "SELECT 1", "--alias", "!!", "--yes",
		"--url", srv.URL, "--api-key", "k")
	wantValidation(t, err)
	if !strings.Contains(err.Error(), "invalid alias") {
		t.Errorf("expected the invalid-alias message, got: %v", err)
	}
}

// TestAliasesSync_UsesConfiguredSeeds pins that a project's alias_seeds
// replace the built-in seed list for `aliases sync`, and that without them
// the built-in list is used.
func TestAliasesSync_UsesConfiguredSeeds(t *testing.T) {
	builtin := useTestAliasSeeds(t)
	srv, _ := newAliasSyncServer(t)
	project := "default_project = \"acme\"\n[projects.acme]\nurl = \"" + srv.URL + "\"\napi_key = \"k\"\n"
	const seeds = "\n[[projects.acme.alias_seeds]]\nalias = \"weekly-revenue\"\nsearch = \"Weekly Revenue\"\n" +
		"\n[[projects.acme.alias_seeds]]\nalias = \"signups\"\nsearch = \"Signups by Channel\"\n"

	cases := []struct {
		name    string
		config  string
		want    []string
		wantNot []string
	}{
		{"configured seeds replace the built-in list", project + seeds,
			[]string{"weekly-revenue", "signups"}, []string{builtin[0].Alias, builtin[1].Alias}},
		{"no configured seeds: the built-in list", project,
			[]string{builtin[0].Alias, builtin[1].Alias}, []string{"weekly-revenue", "signups"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetAliasesSetFlags(t)
			isolateConfigEnv(t)
			aliasesFilePath(t)
			writeRawConfig(t, tc.config)

			if _, _, err := executeMbx(t, "aliases", "sync"); err != nil {
				t.Fatalf("aliases sync: %v", err)
			}
			store, err := aliases.Load()
			if err != nil {
				t.Fatalf("aliases.Load: %v", err)
			}
			for _, alias := range tc.want {
				if a, ok := store.Find(alias); !ok || a.CardID != 500 {
					t.Errorf("expected alias %q -> card 500, got %+v (found=%v)", alias, a, ok)
				}
			}
			for _, alias := range tc.wantNot {
				if _, ok := store.Find(alias); ok {
					t.Errorf("alias %q must not have been synced", alias)
				}
			}
		})
	}
}

// TestSyncSeeds covers the selection helper directly.
func TestSyncSeeds(t *testing.T) {
	builtin := useTestAliasSeeds(t)
	if got := syncSeeds(nil); len(got) != len(builtin) || got[0] != builtin[0] {
		t.Errorf("nil credentials: got %+v, want the built-in list", got)
	}
	if got := syncSeeds(&config.Credentials{}); len(got) != len(builtin) {
		t.Errorf("no configured seeds: got %+v, want the built-in list", got)
	}
	got := syncSeeds(&config.Credentials{AliasSeeds: []config.AliasSeed{{Alias: "a", Search: "A"}}})
	if len(got) != 1 || got[0] != (aliasSeed{Alias: "a", Search: "A"}) {
		t.Errorf("configured seeds: got %+v", got)
	}
}
