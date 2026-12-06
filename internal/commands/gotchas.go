package commands

// W9 — a curated (db, table, column) -> hint table, shared by the SQL-lint
// stderr warning (lintSQLForGotchas, fired pre-flight on every `mbx query`),
// the A3 error-envelope hint (gotchaHint, fired post-flight on an "Unknown
// column" response), and `mbx schema --gotchas`. Before W9, the lint and the
// envelope hint were two independent copies of the same two ordini facts
// (stato/totale_ordine) — this is the one source of truth all three read
// from now, so a wording fix or a newly-discovered trap updates every
// surface at once.
//
// The effective table (effectiveGotchas) is the built-in entries below, bound
// to the project's default database, plus the selected project's [[gotchas]]
// entries from config.toml.
//
// Built-in entries are curated, not generated: every one below was verified
// against a live schema/data query (`mbx schema <table>`,
// `mbx query "SELECT COUNT(*) ..."`) on the date noted in its Hint. A table
// with no verified trap is deliberately left OUT of this list rather than
// padded with a speculative entry: curated means true.

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/nicolasacchi/mbx/internal/config"
)

// gotchaEntry is one curated (db, table, column) trap. Column may name a
// column that exists but is misleading (prodotti.nome exists but is ~87%
// NULL) or a plausible guess that doesn't exist at all (ordini has no
// totale_ordine column) — the mechanism doesn't care which; the Hint text
// carries the actual distinction.
type gotchaEntry struct {
	DB     int
	Table  string
	Column string
	Hint   string
}

// builtinGotchas is the curated seed list. The entries carry no database id:
// they describe the schema behind the project's default database and are
// bound to creds.DefaultDB when the effective table is built (DB is ignored
// here). Order is preserved (not a map — Go map iteration is random) so
// `schema --gotchas` output and its golden test are deterministic.
var builtinGotchas = []gotchaEntry{
	{Table: "ordini", Column: "stato",
		Hint: "the real status column is 'state' (varchar) — values include 'review', 'in_attesa_corriere', 'annullato', 'spedito', 'consegnato'"},
	{Table: "ordini", Column: "totale_ordine",
		Hint: "no revenue column on ordini — use 'mbx ordini-kpi' (gmv field) or SUM(op.prezzo * op.quantita) via ordine_prodotti joined on ordini.id, windowed on customer_confirm_at; the old google_analytics_measures JSON_EXTRACT path is dead (that table has been dropped)"},
	{Table: "prodotti", Column: "nome",
		Hint: "'nome' exists but is ~87% NULL (verified 2026-07-20 live) — the actually-populated product-name column is 'name' (100% filled). Counter-intuitive for an Italian-schema table: the Italian-named column is the sparse one."},
	{Table: "prodotti", Column: "prezzo_min",
		Hint: "prezzo_min/prezzo_max/prezzo_web are ~97-99% NULL or zero on prodotti (verified 2026-07-20 live) — none is a reliable per-product current-price signal at this scale; cross-check against the live cart/checkout pricing flow before using any of them for revenue analysis."},
	{Table: "pharmacy_product_listings", Column: "price",
		Hint: "no 'price' (or 'quantity'/'stock') column on pharmacy_product_listings (verified 2026-07-20 live) — the table is a lean pharmacy x minsan fulfillment_type mapping only: id, pharmacy_code, minsan, fulfillment_type, created_at, updated_at. Price lives on prodotti — see that table's own gotcha here, its price columns are mostly unpopulated too."},
	{Table: "pharmacy_product_listings", Column: "quantity",
		Hint: "same as 'price' above — pharmacy_product_listings has no quantity/stock column, just id, pharmacy_code, minsan, fulfillment_type, created_at, updated_at (verified 2026-07-20 live)."},
	{Table: "coupons", Column: "status",
		Hint: "'status = 1' alone does NOT mean a coupon is live: 99.5% of status=1 rows have published=false (verified 2026-07-20 live) — published and visibility gate usability separately from status. Filter on all three, not status alone."},
}

// gotchaProfile is what binds the built-in list to an instance for this
// invocation: the project's default database and its configured entries.
// Set once by useGotchaProfile (from getClient, or best-effort from
// `schema --gotchas`) before any command logic runs; the zero value means
// "built-ins on config.DefaultDatabase, nothing configured".
var gotchaProfile struct {
	defaultDB  int
	configured []gotchaEntry
}

// useGotchaProfile binds the gotcha table to creds' instance: built-ins
// apply to creds.DefaultDB, and creds.Gotchas (already carrying resolved
// database ids) are added. nil resets to the zero profile.
func useGotchaProfile(creds *config.Credentials) {
	gotchaProfile.defaultDB = 0
	gotchaProfile.configured = nil
	if creds == nil {
		return
	}
	gotchaProfile.defaultDB = creds.DefaultDB
	for _, g := range creds.Gotchas {
		gotchaProfile.configured = append(gotchaProfile.configured,
			gotchaEntry{DB: g.DB, Table: g.Table, Column: g.Column, Hint: g.Hint})
	}
}

func sameGotchaKey(a, b gotchaEntry) bool {
	return a.DB == b.DB && strings.EqualFold(a.Table, b.Table) && strings.EqualFold(a.Column, b.Column)
}

// effectiveGotchas is the one table the lint, the unknown-column hint and
// `schema --gotchas` all read: the built-ins bound to the project's default
// database, followed by the project's configured entries. A configured entry
// for the same (db, table, column) as a built-in replaces it, so a project
// can correct a built-in hint that is wrong for its schema.
func effectiveGotchas() []gotchaEntry {
	db := gotchaProfile.defaultDB
	if db <= 0 {
		db = config.DefaultDatabase
	}
	out := make([]gotchaEntry, 0, len(builtinGotchas)+len(gotchaProfile.configured))
	for _, e := range builtinGotchas {
		e.DB = db
		replaced := false
		for _, c := range gotchaProfile.configured {
			if sameGotchaKey(e, c) {
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, e)
		}
	}
	return append(out, gotchaProfile.configured...)
}

// gotchasForTable returns every effective entry for table, matched
// case-insensitively, on any database. Used by `schema --gotchas <table>`.
func gotchasForTable(table string) []gotchaEntry {
	var out []gotchaEntry
	for _, e := range effectiveGotchas() {
		if strings.EqualFold(e.Table, table) {
			out = append(out, e)
		}
	}
	return out
}

// gotchaColumns lists the columns the effective table flags on (db, table),
// in table order. Used by `mbx schema <table>` to point at the hints.
func gotchaColumns(db int, table string) []string {
	var cols []string
	for _, e := range effectiveGotchas() {
		if e.DB == db && strings.EqualFold(e.Table, table) {
			cols = append(cols, e.Column)
		}
	}
	return cols
}

// lintSQLForGotchas prints a stderr warning for every effective gotcha on db
// whose table AND column both appear in sql as whole identifiers
// (case-insensitive). Suppress with --no-lint or by querying a different
// database.
//
// Both matches are whole-identifier, not substring (see identifierRegex):
//   - column: a plain strings.Contains check on "nome" fires on
//     "cognome"/"denominazione", and "stato" on "acquistato"/"prestato" — a
//     review caught this live with a genuine `u.cognome` join false-triggering
//     the prodotti.nome warning.
//   - table: a substring check on "prodotti" fires on "ordine_prodotti", so a
//     query on that table mentioning `nome` got the prodotti.nome warning.
//     `_` is an identifier character, so ordine_prodotti is not prodotti;
//     `db.prodotti` and a backticked `prodotti` still are.
func lintSQLForGotchas(db int, sql string) {
	for _, e := range effectiveGotchas() {
		if e.DB != db {
			continue
		}
		if !identifierRegex(e.Table).MatchString(sql) {
			continue
		}
		if !identifierRegex(e.Column).MatchString(sql) {
			continue
		}
		fmt.Fprintf(os.Stderr, "warning: %s.%s — %s\n", e.Table, e.Column, e.Hint)
	}
}

// identifierRegex compiles a case-insensitive matcher for name as a whole
// SQL identifier: not preceded or followed by an identifier character
// (letter, digit, underscore). Explicit character classes rather than \b so
// a configured name that itself starts or ends with a non-word character
// still matches sensibly.
//
// Compiled per call rather than cached — the lint runs at most once per
// `mbx query` invocation (not a hot loop), and the effective table depends
// on the invocation's profile, so there is nothing stable to precompute.
func identifierRegex(name string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_])` + regexp.QuoteMeta(name) + `(?:$|[^A-Za-z0-9_])`)
}

// gotchaHint returns the effective hint for an exact (db, table, column)
// match, or "" if none is curated — the caller (the A3 unknown_column
// envelope) still has the column/table names in that case, which is enough
// to point an agent at `mbx schema <table>` or `mbx schema --gotchas`.
func gotchaHint(db int, table, column string) string {
	for _, e := range effectiveGotchas() {
		if sameGotchaKey(e, gotchaEntry{DB: db, Table: table, Column: column}) {
			return e.Hint
		}
	}
	return ""
}
