package commands

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/config"
)

// captureStderr runs fn with os.Stderr redirected to a pipe and returns
// everything written to it. Local to this file — config_test.go's
// captureConfigStdout captures stdout, not stderr, and other test files in
// this package redirect os.Stderr inline rather than via a shared helper.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stderr = w
	fn()
	w.Close()
	os.Stderr = orig
	out, _ := io.ReadAll(r)
	return string(out)
}

// resetGotchaProfile puts the gotcha table back on the zero profile
// (built-ins on config.DefaultDatabase, nothing configured) for a test and
// again after it: the profile is per-invocation state set by getClient, so a
// test that ran a command with another default DB must not leak it.
func resetGotchaProfile(t *testing.T) {
	t.Helper()
	useGotchaProfile(nil)
	t.Cleanup(func() { useGotchaProfile(nil) })
}

// TestLintSQLForGotchas_FiresForEverySeededEntry walks the effective gotcha
// table and asserts the lint fires a warning naming the table+column
// for every single seeded entry — a generalized version of the old
// ordini-only lint test, driven entirely by the shared table so a newly
// curated entry is covered automatically.
func TestLintSQLForGotchas_FiresForEverySeededEntry(t *testing.T) {
	resetGotchaProfile(t)
	if got := effectiveGotchas(); len(got) != len(builtinGotchas) {
		t.Fatalf("zero profile: %d effective entries, want the %d built-ins", len(got), len(builtinGotchas))
	}
	for _, e := range effectiveGotchas() {
		if e.DB != config.DefaultDatabase {
			t.Errorf("zero profile: %s.%s is bound to DB %d, want config.DefaultDatabase", e.Table, e.Column, e.DB)
		}
		sql := "SELECT " + e.Column + " FROM " + e.Table
		out := captureStderr(t, func() {
			lintSQLForGotchas(e.DB, sql)
		})
		if !strings.Contains(out, e.Table) || !strings.Contains(out, e.Column) {
			t.Errorf("lintSQLForGotchas(%d, %q) did not warn about %s.%s — got: %q", e.DB, sql, e.Table, e.Column, out)
		}
	}
}

// TestLintSQLForGotchas_ScopedToDB pins that the lint is per-DB: a built-in
// entry (bound to the default database) must NOT fire against a different db.
func TestLintSQLForGotchas_ScopedToDB(t *testing.T) {
	resetGotchaProfile(t)
	out := captureStderr(t, func() {
		lintSQLForGotchas(31, "SELECT stato FROM ordini")
	})
	if out != "" {
		t.Errorf("expected no warning for db=31 (built-ins apply to the default db), got: %q", out)
	}
}

// TestGotchas_BuiltinsFollowTheDefaultDB pins that the built-in entries carry
// no database id of their own: they apply to the project's default database.
// With default DB 7, the lint and the unknown-column hint fire on DB 7 and
// not on DB 2, and `schema --gotchas` reports db 7.
func TestGotchas_BuiltinsFollowTheDefaultDB(t *testing.T) {
	resetGotchaProfile(t)
	useGotchaProfile(&config.Credentials{DefaultDB: 7})

	for _, e := range builtinGotchas {
		if e.DB != 0 {
			t.Errorf("built-in %s.%s hardcodes DB %d — built-ins must be bound at lookup time", e.Table, e.Column, e.DB)
		}
	}
	const sql = "SELECT stato FROM ordini"
	if out := captureStderr(t, func() { lintSQLForGotchas(7, sql) }); !strings.Contains(out, "ordini.stato") {
		t.Errorf("default DB 7: expected the lint to fire on DB 7, got %q", out)
	}
	if out := captureStderr(t, func() { lintSQLForGotchas(2, sql) }); out != "" {
		t.Errorf("default DB 7: the lint must not fire on DB 2, got %q", out)
	}
	if gotchaHint(7, "ordini", "stato") == "" {
		t.Error("default DB 7: expected the unknown-column hint on DB 7")
	}
	if got := gotchaHint(2, "ordini", "stato"); got != "" {
		t.Errorf("default DB 7: expected no hint on DB 2, got %q", got)
	}
	for _, e := range gotchasForTable("ordini") {
		if e.DB != 7 {
			t.Errorf("default DB 7: schema --gotchas entry %s.%s reports db %d", e.Table, e.Column, e.DB)
		}
	}
}

// TestGotchas_ConfiguredEntries pins the effective table: built-ins plus the
// project's configured entries, read identically by the lint, the
// unknown-column hint and the `schema --gotchas` listing. A configured entry
// keeps its own database id, and one that repeats a built-in's
// (db, table, column) replaces it.
func TestGotchas_ConfiguredEntries(t *testing.T) {
	resetGotchaProfile(t)
	useGotchaProfile(&config.Credentials{DefaultDB: 2, Gotchas: []config.Gotcha{
		{DB: 2, Table: "invoices", Column: "total", Hint: "configured: total is net of VAT"},
		{DB: 31, Table: "events", Column: "ts", Hint: "configured: use event_time"},
		{DB: 2, Table: "ORDINI", Column: "Stato", Hint: "configured override for ordini.stato"},
	}})

	all := effectiveGotchas()
	if want := len(builtinGotchas) + 2; len(all) != want {
		t.Errorf("effective table has %d entries, want %d (built-ins + 2 new; the third replaces a built-in)", len(all), want)
	}

	if out := captureStderr(t, func() { lintSQLForGotchas(2, "SELECT total FROM invoices") }); !strings.Contains(out, "configured: total is net of VAT") {
		t.Errorf("configured gotcha must lint on its db, got %q", out)
	}
	if out := captureStderr(t, func() { lintSQLForGotchas(31, "SELECT ts FROM events") }); !strings.Contains(out, "configured: use event_time") {
		t.Errorf("configured gotcha on another db must lint there, got %q", out)
	}
	if out := captureStderr(t, func() { lintSQLForGotchas(2, "SELECT ts FROM events") }); out != "" {
		t.Errorf("a gotcha configured for db 31 must not lint on db 2, got %q", out)
	}
	if got := gotchaHint(31, "events", "ts"); got != "configured: use event_time" {
		t.Errorf("gotchaHint must read configured entries, got %q", got)
	}
	if got := gotchasForTable("events"); len(got) != 1 || got[0].DB != 31 {
		t.Errorf("gotchasForTable(events) = %+v, want the one configured entry on db 31", got)
	}

	// The override: one warning, one hint, with the configured wording.
	out := captureStderr(t, func() { lintSQLForGotchas(2, "SELECT stato FROM ordini") })
	if strings.Count(out, "warning:") != 1 || !strings.Contains(out, "configured override for ordini.stato") {
		t.Errorf("expected exactly the configured ordini.stato warning, got %q", out)
	}
	if got := gotchaHint(2, "ordini", "stato"); got != "configured override for ordini.stato" {
		t.Errorf("gotchaHint must return the configured override, got %q", got)
	}
}

// TestGotchaHint_MatchesLintedEntries pins that gotchaHint (the A3
// error-envelope hint) and lintSQLForGotchas (the pre-flight stderr warning)
// read from the SAME table: every entry lintSQLForGotchas can fire on also
// resolves via gotchaHint to the identical Hint text.
func TestGotchaHint_MatchesLintedEntries(t *testing.T) {
	resetGotchaProfile(t)
	for _, e := range effectiveGotchas() {
		got := gotchaHint(e.DB, e.Table, e.Column)
		if got != e.Hint {
			t.Errorf("gotchaHint(%d, %q, %q) = %q, want %q", e.DB, e.Table, e.Column, got, e.Hint)
		}
	}
}

// TestGotchaHint_UnknownColumnReturnsEmpty pins the "no curated entry" case
// stays silent rather than fabricating a hint.
func TestGotchaHint_UnknownColumnReturnsEmpty(t *testing.T) {
	resetGotchaProfile(t)
	if got := gotchaHint(2, "ordini", "some_column_nobody_curated"); got != "" {
		t.Errorf("expected empty hint for an uncurated column, got %q", got)
	}
	if got := gotchaHint(2, "some_table_nobody_curated", "stato"); got != "" {
		t.Errorf("expected empty hint for an uncurated table, got %q", got)
	}
}

// TestOrdiniHintSharedSource is the carried-review "shared source" test:
// mutating the built-in list changes what BOTH lintSQLForGotchas and
// gotchaHint report, proving there's exactly one copy of the data, not two
// that could drift the way the pre-W9 lint/ordiniHint split did.
func TestOrdiniHintSharedSource(t *testing.T) {
	resetGotchaProfile(t)
	orig := builtinGotchas
	defer func() { builtinGotchas = orig }()

	builtinGotchas = []gotchaEntry{
		{Table: "widgets", Column: "gizmo", Hint: "test-only sentinel hint"},
	}

	if got := gotchaHint(2, "widgets", "gizmo"); got != "test-only sentinel hint" {
		t.Errorf("gotchaHint did not pick up the mutated table: got %q", got)
	}
	out := captureStderr(t, func() {
		lintSQLForGotchas(2, "SELECT gizmo FROM widgets")
	})
	if !strings.Contains(out, "test-only sentinel hint") {
		t.Errorf("lintSQLForGotchas did not pick up the mutated table: got %q", out)
	}

	// And the ordini entries the mutation clobbered must now be gone from
	// BOTH surfaces — proves neither one has a second, independent copy.
	if got := gotchaHint(2, "ordini", "stato"); got != "" {
		t.Errorf("expected the clobbered ordini entry to be gone from gotchaHint, got %q", got)
	}
	out2 := captureStderr(t, func() {
		lintSQLForGotchas(2, "SELECT stato FROM ordini")
	})
	if out2 != "" {
		t.Errorf("expected the clobbered ordini entry to be gone from the lint, got %q", out2)
	}
}

// TestLintSQLForGotchas_WordBoundaryNotSubstring is the review-caught
// regression test: a plain strings.Contains check on "nome" false-fires on
// any SQL containing "cognome" (proved live with a real `u.cognome` join) —
// same latent class as "stato" firing on "acquistato"/"prestato", which
// predates this wave but shares the fix. Column matching must be a
// case-insensitive whole word, not a substring.
func TestLintSQLForGotchas_WordBoundaryNotSubstring(t *testing.T) {
	cases := []struct {
		name       string
		sql        string
		wantColumn string // column whose warning must NOT fire
	}{
		{"cognome join does not fire prodotti.nome", "SELECT p.id, u.cognome FROM prodotti p JOIN users u ON u.id = p.user_id", "nome"},
		{"acquistato does not fire ordini.stato", "SELECT acquistato FROM ordini", "stato"},
		{"prestato does not fire ordini.stato", "SELECT prestato FROM ordini", "stato"},
	}
	resetGotchaProfile(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := captureStderr(t, func() {
				lintSQLForGotchas(2, tc.sql)
			})
			if strings.Contains(out, "."+tc.wantColumn+" —") {
				t.Errorf("false positive: %q must NOT fire the %q warning, got: %q", tc.sql, tc.wantColumn, out)
			}
		})
	}
}

// TestLintSQLForGotchas_WholeWordStillFires pins the positive side: a bare
// whole-word reference to a curated column still fires, word-boundary
// matching didn't just suppress everything.
func TestLintSQLForGotchas_WholeWordStillFires(t *testing.T) {
	cases := []struct {
		name   string
		sql    string
		column string
		table  string
	}{
		{"bare nome fires prodotti.nome", "SELECT nome FROM prodotti", "nome", "prodotti"},
		{"qualified p.nome fires prodotti.nome", "SELECT p.nome FROM prodotti p", "nome", "prodotti"},
		{"bare stato fires ordini.stato", "SELECT stato FROM ordini", "stato", "ordini"},
		{"qualified o.stato fires ordini.stato", "SELECT o.stato FROM ordini o", "stato", "ordini"},
	}
	resetGotchaProfile(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := captureStderr(t, func() {
				lintSQLForGotchas(2, tc.sql)
			})
			if !strings.Contains(out, tc.table+"."+tc.column) {
				t.Errorf("expected %q to fire the %s.%s warning, got: %q", tc.sql, tc.table, tc.column, out)
			}
		})
	}
}

// TestLintSQLForGotchas_TableIsAWholeIdentifier pins the table half of the
// match. It used to be a substring check, so a query on ordine_prodotti that
// mentioned `nome` got the prodotti.nome warning. The table must appear as a
// whole identifier — `_` is an identifier character — while the usual ways of
// writing a table name (schema-qualified, backticked, quoted, at the very
// start or end of the statement, any case) still match.
func TestLintSQLForGotchas_TableIsAWholeIdentifier(t *testing.T) {
	resetGotchaProfile(t)
	cases := []struct {
		name string
		sql  string
		want bool // prodotti.nome warning expected
	}{
		{"bare table", "SELECT nome FROM prodotti", true},
		{"schema-qualified", "SELECT nome FROM db.prodotti", true},
		{"backticked", "SELECT nome FROM `prodotti`", true},
		{"backticked and qualified", "SELECT `nome` FROM `db`.`prodotti` p", true},
		{"double-quoted", `SELECT nome FROM "prodotti"`, true},
		{"upper case", "SELECT NOME FROM PRODOTTI", true},
		{"table first, column last", "prodotti: nome", true},
		{"followed by punctuation", "SELECT nome FROM (SELECT * FROM prodotti) x", true},
		{"joined", "SELECT p.nome FROM ordini o JOIN prodotti p ON p.id = o.id", true},
		{"ordine_prodotti is another table", "SELECT nome FROM ordine_prodotti", false},
		{"ordine_prodotti, qualified column", "SELECT op.nome FROM ordine_prodotti op", false},
		{"prodotti_storico is another table", "SELECT nome FROM prodotti_storico", false},
		{"prodotti2 is another table", "SELECT nome FROM prodotti2", false},
		{"both tables present", "SELECT p.nome FROM ordine_prodotti op JOIN prodotti p ON p.id = op.prodotto_id", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := captureStderr(t, func() { lintSQLForGotchas(2, tc.sql) })
			if got := strings.Contains(out, "prodotti.nome"); got != tc.want {
				t.Errorf("%q: prodotti.nome warning fired = %v, want %v (stderr %q)", tc.sql, got, tc.want, out)
			}
		})
	}
}

// TestGotchasForTable pins the filter helper `schema --gotchas <table>` uses.
func TestGotchasForTable(t *testing.T) {
	resetGotchaProfile(t)
	entries := gotchasForTable("ordini")
	if len(entries) != 2 {
		t.Fatalf("gotchasForTable(\"ordini\") = %d entries, want 2 (stato, totale_ordine)", len(entries))
	}
	for _, e := range entries {
		if e.Table != "ordini" {
			t.Errorf("gotchasForTable returned a non-ordini entry: %+v", e)
		}
	}
	// Case-insensitive table match.
	if got := gotchasForTable("ORDINI"); len(got) != 2 {
		t.Errorf("gotchasForTable should match case-insensitively, got %d entries", len(got))
	}
	if got := gotchasForTable("no_such_table"); len(got) != 0 {
		t.Errorf("gotchasForTable(\"no_such_table\") = %d entries, want 0", len(got))
	}
}

// TestSchemaGotchas_JSONGolden pins `mbx schema --gotchas`'s JSON output
// shape: an array of {db, table, column, hint} objects, unfiltered (all
// seeded entries) when no table arg is given, filtered to one table's
// entries when it is.
func TestSchemaGotchas_JSONGolden(t *testing.T) {
	isolateConfigEnv(t)
	resetGotchaProfile(t)
	origJSON := jsonFlag
	jsonFlag = true
	defer func() { jsonFlag = origJSON }()

	stdout := captureConfigStdout(t, func() {
		if err := runSchemaGotchas(schemaCmd, nil); err != nil {
			t.Fatalf("runSchemaGotchas: %v", err)
		}
	})
	for _, e := range builtinGotchas {
		if !strings.Contains(stdout, e.Table) || !strings.Contains(stdout, e.Column) {
			t.Errorf("expected unfiltered --gotchas output to contain %s.%s, got: %s", e.Table, e.Column, stdout)
		}
	}

	filtered := captureConfigStdout(t, func() {
		if err := runSchemaGotchas(schemaCmd, []string{"coupons"}); err != nil {
			t.Fatalf("runSchemaGotchas: %v", err)
		}
	})
	if !strings.Contains(filtered, "coupons") {
		t.Errorf("expected filtered output to contain coupons, got: %s", filtered)
	}
	if strings.Contains(filtered, "\"table\":\"ordini\"") {
		t.Errorf("expected filtered output to NOT contain ordini entries, got: %s", filtered)
	}
}

// gotchaProjectConfig is a project whose default database is 7 and which
// configures one gotcha on that database (db omitted) and one on another.
func gotchaProjectConfig(url string) string {
	return `
default_project = "acme"

[projects.acme]
url = "` + url + `"
api_key = "k"
default_db = 7

[[projects.acme.gotchas]]
table  = "invoices"
column = "total"
hint   = "configured: total is net of VAT"

[[projects.acme.gotchas]]
db     = 31
table  = "events"
column = "ts"
hint   = "configured: use event_time"
`
}

// TestSchemaGotchas_OfflineWithProjectProfile pins `schema --gotchas` end to
// end: it makes no HTTP request, binds the built-ins to the project's default
// database, and lists the project's configured entries — unfiltered and
// filtered by table.
func TestSchemaGotchas_OfflineWithProjectProfile(t *testing.T) {
	srv := failIfCalled(t)
	defer srv.Close()
	isolateConfigEnv(t)
	resetGotchaProfile(t)
	writeRawConfig(t, gotchaProjectConfig(srv.URL))

	stdout, _, err := executeMbx(t, "schema", "--gotchas", "--json")
	if err != nil {
		t.Fatalf("schema --gotchas: %v", err)
	}
	entries := gjson.Parse(stdout).Array()
	if want := len(builtinGotchas) + 2; len(entries) != want {
		t.Fatalf("got %d entries, want %d (built-ins + 2 configured): %s", len(entries), want, stdout)
	}
	byKey := map[string]gjson.Result{}
	for _, e := range entries {
		byKey[e.Get("table").String()+"."+e.Get("column").String()] = e
	}
	for key, wantDB := range map[string]int64{
		"ordini.stato":   7, // built-in, bound to the project's default db
		"coupons.status": 7,
		"invoices.total": 7, // configured, db omitted -> project default
		"events.ts":      31,
	} {
		e, ok := byKey[key]
		if !ok {
			t.Errorf("missing %s in: %s", key, stdout)
			continue
		}
		if e.Get("db").Int() != wantDB {
			t.Errorf("%s: db = %d, want %d", key, e.Get("db").Int(), wantDB)
		}
	}
	if byKey["invoices.total"].Get("hint").String() != "configured: total is net of VAT" {
		t.Errorf("configured hint missing: %s", stdout)
	}

	filtered, _, err := executeMbx(t, "schema", "--gotchas", "events", "--json")
	if err != nil {
		t.Fatalf("schema --gotchas events: %v", err)
	}
	if got := gjson.Parse(filtered).Array(); len(got) != 1 || got[0].Get("hint").String() != "configured: use event_time" {
		t.Errorf("filtered listing = %s, want the one configured events entry", filtered)
	}
}

// TestSchemaGotchas_FallsBackWithoutCredentials pins the other half of
// "offline": with no credentials at all, and with a config file that cannot
// be used, `schema --gotchas` still lists the built-ins on
// config.DefaultDatabase instead of failing.
func TestSchemaGotchas_FallsBackWithoutCredentials(t *testing.T) {
	for _, tc := range []struct {
		name     string
		config   string
		wantNote bool
	}{
		{name: "no credentials anywhere"},
		{name: "malformed config file", config: "this is = not [valid toml", wantNote: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateConfigEnv(t)
			resetGotchaProfile(t)
			if tc.config != "" {
				writeRawConfig(t, tc.config)
			}
			stdout, stderr, err := executeMbx(t, "schema", "--gotchas", "--json")
			if err != nil {
				t.Fatalf("schema --gotchas must not fail without credentials: %v", err)
			}
			entries := gjson.Parse(stdout).Array()
			if len(entries) != len(builtinGotchas) {
				t.Fatalf("got %d entries, want the %d built-ins: %s", len(entries), len(builtinGotchas), stdout)
			}
			for _, e := range entries {
				if e.Get("db").Int() != config.DefaultDatabase {
					t.Errorf("fallback entry %s is on db %d, want config.DefaultDatabase", e.Raw, e.Get("db").Int())
				}
			}
			if got := strings.Contains(stderr, "note: showing the built-in gotchas"); got != tc.wantNote {
				t.Errorf("fallback note printed = %v, want %v (stderr %q)", got, tc.wantNote, stderr)
			}
		})
	}
}

// TestQuery_LintUsesProjectProfile drives the lint through `mbx query` with a
// project whose default database is 7: the built-in warnings fire for a query
// on DB 7 (the default) and not for one on DB 2, a configured gotcha fires on
// its own database, and the unknown-column envelope hint reads the same
// table.
func TestQuery_LintUsesProjectProfile(t *testing.T) {
	var mu sync.Mutex
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		failing := fail
		mu.Unlock()
		if failing {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"status":"failed","error":"Unknown column 'total' in 'field list'","error_type":"invalid-query"}`))
			return
		}
		_, _ = w.Write([]byte(datasetBody(1)))
	}))
	defer srv.Close()
	isolateConfigEnv(t)
	resetGotchaProfile(t)
	writeRawConfig(t, gotchaProjectConfig(srv.URL))

	cases := []struct {
		name string
		args []string
		want string // "" = no warning at all
	}{
		{"built-in on the default db (7)", []string{"query", "SELECT stato FROM ordini"}, "warning: ordini.stato"},
		{"built-in, default db spelled out", []string{"query", "SELECT stato FROM ordini", "--database", "7"}, "warning: ordini.stato"},
		{"built-in does not fire on db 2", []string{"query", "SELECT stato FROM ordini", "--database", "2"}, ""},
		{"configured on the default db", []string{"query", "SELECT total FROM invoices"}, "warning: invoices.total — configured: total is net of VAT"},
		{"configured on db 31", []string{"query", "SELECT ts FROM events", "--database", "31"}, "warning: events.ts — configured: use event_time"},
		{"configured for db 31 does not fire on the default db", []string{"query", "SELECT ts FROM events"}, ""},
		{"--no-lint", []string{"query", "SELECT stato FROM ordini", "--no-lint"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr, err := executeMbx(t, tc.args...)
			if err != nil {
				t.Fatalf("%v: %v", tc.args, err)
			}
			if tc.want == "" {
				if strings.Contains(stderr, "warning:") {
					t.Errorf("expected no lint warning, got %q", stderr)
				}
				return
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("expected %q on stderr, got %q", tc.want, stderr)
			}
		})
	}

	mu.Lock()
	fail = true
	mu.Unlock()
	_, stderr, err := executeMbx(t, "query", "SELECT total FROM invoices", "--no-lint")
	if err == nil {
		t.Fatal("expected the failed query to be an error")
	}
	lines := envelopeLines(stderr)
	if len(lines) != 1 {
		t.Fatalf("expected one envelope, got %q", lines)
	}
	if got := gjson.Get(lines[0], "error.hint").String(); got != "configured: total is net of VAT" {
		t.Errorf("unknown-column hint = %q, want the configured gotcha's hint (envelope %s)", got, lines[0])
	}
	if got := gjson.Get(lines[0], "error.db").Int(); got != 7 {
		t.Errorf("envelope db = %d, want 7", got)
	}
}
