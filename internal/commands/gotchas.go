package commands

// Schema gotchas: a curated (db, table, column) -> hint list, shared by the
// warning before a query runs, the hint when it fails and `mbx schema
// --gotchas`.
//
// The entries describe a private database, so they are not compiled in: they
// live in gotchas.toml in the mbx config directory, which mbx only reads.

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/nicolasacchi/mbx/internal/config"
)

const gotchasFileName = "gotchas.toml"

// gotchasExample is the entry format shown when no gotchas are configured.
const gotchasExample = `[[gotchas]]
db = 2
table = "orders"
column = "status_text"
hint = "no such column — the real one is 'status' (verified 2026-01-31)"`

// gotchaEntry is one curated (db, table, column) trap. Column may name a
// column that exists but is misleading (e.g. mostly NULL) or a plausible
// guess that doesn't exist at all — the mechanism doesn't care which; the
// Hint text carries the actual distinction.
type gotchaEntry struct {
	DB     int    `toml:"db"`
	Table  string `toml:"table"`
	Column string `toml:"column"`
	Hint   string `toml:"hint"`
}

// schemaNote is a header note `mbx schema <table>` prints on stderr.
type schemaNote struct {
	DB    int    `toml:"db"`
	Table string `toml:"table"`
	Note  string `toml:"note"`
}

// gotchaFile is the on-disk shape of gotchas.toml. Both are lists, not maps,
// so every surface reports entries in file order.
type gotchaFile struct {
	Gotchas []gotchaEntry `toml:"gotchas"`
	Notes   []schemaNote  `toml:"notes"`
}

// loadGotchas reads gotchas.toml and returns its path alongside the content.
// A missing file is an empty gotchaFile, not an error.
func loadGotchas() (gotchaFile, string, error) {
	var g gotchaFile
	path, _, err := config.LoadPrivate(gotchasFileName, &g)
	if err != nil {
		return gotchaFile{}, path, &validationError{msg: err.Error()}
	}
	for i, e := range g.Gotchas {
		if e.DB <= 0 || e.Table == "" || e.Column == "" || e.Hint == "" {
			return gotchaFile{}, path, &validationError{msg: fmt.Sprintf("invalid %s: [[gotchas]] entry %d needs db, table, column and hint", path, i+1)}
		}
	}
	for i, n := range g.Notes {
		if n.DB <= 0 || n.Table == "" || n.Note == "" {
			return gotchaFile{}, path, &validationError{msg: fmt.Sprintf("invalid %s: [[notes]] entry %d needs db, table and note", path, i+1)}
		}
	}
	return g, path, nil
}

// sharedGotchas is the once-per-process view for commands whose own job is
// something else (query, schema <table>, the error envelope): a malformed
// file costs them one stderr warning, never a failure.
var sharedGotchas = sync.OnceValue(loadGotchasOrWarn)

func loadGotchasOrWarn() gotchaFile {
	g, _, err := loadGotchas()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: schema gotchas disabled — %v\n", err)
	}
	return g
}

// gotchasForTable returns every entry for table, matched case-insensitively.
// Used by `schema --gotchas <table>`.
func gotchasForTable(entries []gotchaEntry, table string) []gotchaEntry {
	var out []gotchaEntry
	for _, e := range entries {
		if strings.EqualFold(e.Table, table) {
			out = append(out, e)
		}
	}
	return out
}

// lintSQLForGotchas warns on stderr about every entry of this db whose table
// name appears in sql and whose column appears there as a whole word: "username"
// must not match an entry for "name". --no-lint suppresses it.
func lintSQLForGotchas(db int, sql string) {
	lower := strings.ToLower(sql)
	for _, e := range sharedGotchas().Gotchas {
		if e.DB != db {
			continue
		}
		if !strings.Contains(lower, strings.ToLower(e.Table)) {
			continue
		}
		if !columnWordRegex(e.Column).MatchString(sql) {
			continue
		}
		fmt.Fprintf(os.Stderr, "warning: %s.%s — %s\n", e.Table, e.Column, e.Hint)
	}
}

// columnWordRegex compiles a case-insensitive whole-word matcher for a
// column name. Compiled per call rather than cached — lintSQLForGotchas
// runs at most once per `mbx query` invocation (not a hot loop).
func columnWordRegex(column string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(column) + `\b`)
}

// gotchaHint returns the hint for an exact (db, table, column), or "".
func gotchaHint(db int, table, column string) string {
	for _, e := range sharedGotchas().Gotchas {
		if e.DB == db && strings.EqualFold(e.Table, table) && strings.EqualFold(e.Column, column) {
			return e.Hint
		}
	}
	return ""
}
