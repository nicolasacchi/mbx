package commands

// Explains an "unknown column" or "unknown table" answer from the real
// schema: which tables the name was looked for in, similar names that do
// exist, and the columns of those tables. Everything here is best-effort and
// runs only after a failure: when a lookup fails or the query is not fully
// understood, the hint gets shorter, never speculative.

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/client"
)

const (
	metadataLookupTimeout = 3 * time.Second
	metadataMaxRows       = 10000
	maxLookupTables       = 8  // beyond this, columns are not looked up
	maxSimilarNames       = 5  // per hint
	maxListedColumns      = 40 // per hint, shared by its tables
)

// explainMissing fills table, column and hint of an unknown-name envelope.
func explainMissing(env *errorEnvelope, missing client.MissingName, c *client.Client, sql string) {
	ctx, cancel := context.WithTimeout(ctxBg(), metadataLookupTimeout)
	defer cancel()
	meta := &metadata{ctx: ctx, c: c, db: env.DB, postgres: missing.Postgres}
	scopes := parseSQLScopes(sql, missing.Postgres)
	if missing.Kind == "unknown_table" {
		env.Table = missing.Name
		env.Hint = tableHint(meta, missing.Name, scopes)
		return
	}
	env.Column = missing.Name
	if scopes == nil {
		return
	}
	m := findMissingColumn(scopes, missing, meta)
	env.Table = m.soleTable()
	for _, r := range uniqueTables(m.searched) {
		if hint := gotchaHint(env.DB, r.name, m.column); hint != "" {
			m.note(r.name + ": " + hint)
		}
	}
	env.Hint = m.hint(env.DB)
}

func splitQualified(name string) (qualifier, column string) {
	i := strings.LastIndexByte(name, '.')
	if i < 0 {
		return "", name
	}
	qualifier = name[:i]
	if j := strings.LastIndexByte(qualifier, '.'); j >= 0 {
		qualifier = qualifier[j+1:]
	}
	return qualifier, name[i+1:]
}

// --- schema lookups ---

type metadata struct {
	ctx      context.Context
	c        *client.Client
	db       int
	postgres bool
	columns  map[string][]string // by lower-case table name; absent = not known
}

var (
	metadataCacheMu sync.Mutex
	metadataCache   = map[string][]gjson.Result{} // by database and query
)

// rows runs a metadata query; nil on any failure or on a possibly cut answer.
func (m *metadata) rows(sql string) []gjson.Result {
	if m.c == nil || m.db <= 0 {
		return nil
	}
	key := fmt.Sprintf("%d %s", m.db, sql)
	metadataCacheMu.Lock()
	cached, ok := metadataCache[key]
	metadataCacheMu.Unlock()
	if ok {
		return cached
	}
	resp, err := m.c.PostQuery(m.ctx, "/api/dataset", map[string]any{
		"database":    m.db,
		"type":        "native",
		"native":      map[string]any{"query": sql},
		"constraints": map[string]any{"max-results": metadataMaxRows, "max-results-bare-rows": metadataMaxRows},
	})
	if err != nil || datasetBodyError(resp) != nil {
		return nil
	}
	rows := gjson.GetBytes(resp, "data.rows").Array()
	if len(rows) >= metadataMaxRows || serverRowLimit(resp, len(rows)) > 0 {
		return nil
	}
	metadataCacheMu.Lock()
	metadataCache[key] = rows
	metadataCacheMu.Unlock()
	return rows
}

// lookupNameRe admits the names that need no escaping inside a SQL literal.
var lookupNameRe = regexp.MustCompile(`^[\p{L}\p{N}_$ -]+$`)

// schemaFilter restricts a lookup to the named schema, or to the one an
// unqualified name resolves in.
func (m *metadata) schemaFilter(schema string) string {
	switch {
	case schema != "":
		return "TABLE_SCHEMA = '" + schema + "'"
	case m.postgres:
		return "TABLE_SCHEMA = ANY (current_schemas(false))"
	default:
		return "TABLE_SCHEMA = DATABASE()"
	}
}

// load reads the columns of the first maxLookupTables tables in one
// round-trip. One SELECT per table, because MariaDB opens every table for an OR
// on INFORMATION_SCHEMA.
func (m *metadata) load(rels []*sqlRelation) {
	m.columns = map[string][]string{}
	var names, parts []string
	seen := map[string]bool{}
	for _, r := range rels {
		if len(names) == maxLookupTables {
			break
		}
		key := strings.ToLower(r.tableName())
		if r.kind != relTable || seen[key] || !lookupNameRe.MatchString(r.name) || r.schema != "" && !lookupNameRe.MatchString(r.schema) {
			continue
		}
		seen[key] = true
		cond := "TABLE_NAME = '" + r.name + "'"
		if m.postgres {
			// Unquoted names are folded to lower case.
			cond = "LOWER(TABLE_NAME) = '" + strings.ToLower(r.name) + "'"
		}
		parts = append(parts, fmt.Sprintf(
			"SELECT %d AS i, ORDINAL_POSITION AS p, TABLE_SCHEMA AS s, TABLE_NAME AS t, COLUMN_NAME AS c FROM INFORMATION_SCHEMA.COLUMNS WHERE %s AND %s",
			len(names), m.schemaFilter(r.schema), cond))
		names = append(names, key)
	}
	if len(names) == 0 {
		return
	}
	columns := make([][]string, len(names))
	owner := make([]string, len(names))
	ambiguous := make([]bool, len(names))
	for _, row := range m.rows(strings.Join(parts, " UNION ALL ") + " ORDER BY 1, 2") {
		cells := row.Array()
		if len(cells) != 5 || cells[0].Int() < 0 || int(cells[0].Int()) >= len(names) {
			return
		}
		i, table := cells[0].Int(), cells[2].String()+"."+cells[3].String()
		if owner[i] != "" && owner[i] != table {
			ambiguous[i] = true // same name in two schemas
		}
		owner[i] = table
		columns[i] = append(columns[i], cells[4].String())
	}
	for i, name := range names {
		if len(columns[i]) > 0 && !ambiguous[i] {
			m.columns[name] = columns[i]
		}
	}
}

// columnsOf returns nil when the columns of the relation are not known.
func (m *metadata) columnsOf(r *sqlRelation) []string {
	if r.kind != relTable {
		return nil
	}
	return m.columns[strings.ToLower(r.tableName())]
}

func (m *metadata) has(r *sqlRelation, column string) bool {
	return containsFold(m.columnsOf(r), column)
}

func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}

// --- unknown table ---

func tableHint(m *metadata, reported string, scopes *sqlScopes) string {
	schema, name := splitQualified(reported)
	var parts []string
	if scopes != nil {
		if near := similarNames(name, scopes.ctes); len(near) > 0 {
			parts = append(parts, "similar WITH names in the query: "+strings.Join(near, ", "))
		}
	}
	if schema == "" || lookupNameRe.MatchString(schema) {
		var tables []string
		for _, row := range m.rows("SELECT TABLE_NAME FROM INFORMATION_SCHEMA.TABLES WHERE " + m.schemaFilter(schema)) {
			tables = append(tables, row.Get("0").String())
		}
		if near := similarNames(name, tables); len(near) > 0 {
			parts = append(parts, "similar tables that exist: "+strings.Join(near, ", "))
		} else if len(tables) > 0 {
			parts = append(parts, fmt.Sprintf("none of the %d tables there has a similar name", len(tables)))
		}
	}
	if m.db > 0 {
		parts = append(parts, fmt.Sprintf("all tables: mbx tables list --database %d", m.db))
	}
	return strings.Join(parts, "; ")
}

// --- unknown column ---

// missingColumn is what could be established about an unknown column.
type missingColumn struct {
	name     string
	column   string
	notes    []string
	searched []*sqlRelation // each lacks the column, as far as is known
	nearby   []*sqlRelation // other tables visible there
	meta     *metadata
}

func findMissingColumn(s *sqlScopes, missing client.MissingName, meta *metadata) *missingColumn {
	qualifier, column := splitQualified(missing.Name)
	m := &missingColumn{name: missing.Name, column: column, meta: meta}
	refs := s.references(qualifier, column)
	if qualifier != "" && len(refs) == 0 {
		// A column whose own name has a dot in it.
		if whole := s.references("", missing.Name); len(whole) > 0 {
			qualifier, m.column, refs = "", missing.Name, whole
		}
	}
	// Each reference is looked up in the tables visible at its place.
	type lookup struct {
		targets, visible []*sqlRelation
		ownAlias         bool // the name is an output alias of the same SELECT
	}
	var lookups []lookup
	var wanted, others []*sqlRelation
	inFrom := missing.Clause == "from clause" // JOIN ... USING(name)
	for _, k := range refs {
		b := s.blockOf[k]
		if b == nil || b.setOperand && b.orderPos >= 0 && k > b.orderPos {
			return m // e.g. ORDER BY on a whole UNION: no single table to name
		}
		if inFrom && (k < b.fromPos || k >= b.fromEnd) {
			continue
		}
		l := lookup{ownAlias: qualifier == "" && b.aliases[strings.ToLower(m.column)]}
		for at := b; at != nil; at = at.outer {
			l.visible = append(l.visible, at.visibleAt(k)...)
		}
		if qualifier == "" {
			l.targets = l.visible
		} else {
			for _, r := range l.visible {
				if r.answersTo(qualifier) {
					l.targets = []*sqlRelation{r}
					break
				}
			}
		}
		wanted = append(wanted, l.targets...)
		others = append(others, l.visible...)
		lookups = append(lookups, l)
	}
	meta.load(append(wanted, others...))

	// Only one of the references has to be the failing one, so those that
	// the real schema clears are dropped.
	var failing []lookup
	cleared := map[*sqlRelation]bool{}
	allKnown := true
	for _, l := range lookups {
		ok, known := false, len(l.targets) > 0
		for _, r := range l.targets {
			if meta.has(r, m.column) {
				ok, cleared[r] = true, true
			}
			known = known && meta.columnsOf(r) != nil
		}
		if ok && !inFrom {
			continue
		}
		allKnown = allKnown && known
		failing = append(failing, l)
	}

	if len(failing) == 0 {
		for _, r := range uniqueTables(s.rels) {
			if cleared[r] {
				m.notes = append(m.notes, fmt.Sprintf("%s has a column %s, but %s is not visible where the query uses it", r.tableName(), m.column, m.name))
			}
		}
		return m
	}
	// Several failing places are certain only if the schema condemns each.
	for _, l := range failing[1:] {
		if !allKnown && !sameRelations(l.targets, failing[0].targets) {
			return m
		}
	}
	where := "there"
	if missing.Clause != "" {
		where = "in the " + missing.Clause
	}
	for _, l := range failing {
		if l.ownAlias {
			m.note(fmt.Sprintf("%s is an output alias of the same SELECT and cannot be used %s: repeat its expression or wrap the SELECT in a subquery", m.column, where))
		}
		if qualifier != "" && len(l.targets) == 0 {
			m.explainQualifier(qualifier, l.visible, s.rels)
			continue
		}
		for _, r := range l.targets {
			// USING(x) fails when either side lacks x.
			if !meta.has(r, m.column) {
				m.searched = append(m.searched, r)
			}
		}
		if qualifier != "" {
			m.nearby = append(m.nearby, l.visible...)
		}
	}
	return m
}

func (m *missingColumn) note(text string) {
	if !containsFold(m.notes, text) {
		m.notes = append(m.notes, text)
	}
}

// explainQualifier handles q.column where q names nothing visible.
func (m *missingColumn) explainQualifier(qualifier string, visible, all []*sqlRelation) {
	for _, r := range visible {
		if strings.EqualFold(r.name, qualifier) {
			m.note(fmt.Sprintf("%s has the alias %s there: write %s instead of %s", r.tableName(), r.alias, r.alias, qualifier))
			if !m.meta.has(r, m.column) {
				m.searched = append(m.searched, r)
			}
			return
		}
	}
	for _, r := range all {
		if r.answersTo(qualifier) || strings.EqualFold(r.name, qualifier) {
			m.note(fmt.Sprintf("%s belongs to another part of the query and may not be visible where %s is used", qualifier, m.name))
			return
		}
	}
	m.note(fmt.Sprintf("the query has no table or alias named %s", qualifier))
}

func sameRelations(a, b []*sqlRelation) bool {
	a, b = uniqueTables(a), uniqueTables(b)
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] && (a[i].kind != relTable || b[i].kind != relTable || !strings.EqualFold(a[i].tableName(), b[i].tableName())) {
			return false
		}
	}
	return true
}

// uniqueTables drops repeated uses of the same table.
func uniqueTables(rels []*sqlRelation) []*sqlRelation {
	var out []*sqlRelation
	seen := map[string]bool{}
	seenRel := map[*sqlRelation]bool{}
	for _, r := range rels {
		key := strings.ToLower(r.tableName())
		if seenRel[r] || r.kind == relTable && seen[key] {
			continue
		}
		seenRel[r] = true
		if r.kind == relTable {
			seen[key] = true
		}
		out = append(out, r)
	}
	return out
}

// soleTable is the table to blame, "" unless there is exactly one.
func (m *missingColumn) soleTable() string {
	if u := uniqueTables(m.searched); len(u) == 1 && u[0].kind == relTable {
		return u[0].tableName()
	}
	return ""
}

func describeRelation(r *sqlRelation) string {
	switch {
	case r.kind == relCTE:
		return "the WITH query " + r.name
	case r.kind == relDerived && r.alias == "":
		return "an unnamed subquery"
	case r.kind == relDerived:
		return "the subquery " + r.alias
	case r.alias != "" && !strings.EqualFold(r.alias, r.name):
		return r.tableName() + " (" + r.alias + ")"
	}
	return r.tableName()
}

func (m *missingColumn) hint(db int) string {
	parts := append([]string{}, m.notes...)
	searched := uniqueTables(m.searched)
	if len(searched) == 0 {
		return strings.Join(parts, "; ")
	}

	var names []string
	for _, r := range searched {
		names = append(names, describeRelation(r))
	}
	parts = append(parts, fmt.Sprintf("%s was looked for in %s", m.column, boundedList(names, maxLookupTables)))

	// The same column in another table of the query is the likeliest slip.
	for _, r := range uniqueTables(m.nearby) {
		if m.meta.has(r, m.column) {
			parts = append(parts, describeRelation(r)+" has a column "+m.column)
		}
	}

	var candidates []string
	var known []*sqlRelation
	for _, r := range searched {
		columns := m.meta.columnsOf(r)
		if len(columns) == 0 {
			continue
		}
		known = append(known, r)
		for _, col := range columns {
			if len(searched) > 1 {
				col = r.tableName() + "." + col
			}
			candidates = append(candidates, col)
		}
	}
	if len(known) > 0 {
		if near := similarNames(m.column, candidates); len(near) > 0 {
			parts = append(parts, "similar columns that exist: "+strings.Join(near, ", "))
		}
	}
	for _, r := range known {
		parts = append(parts, fmt.Sprintf("columns of %s: %s", r.tableName(), boundedList(m.meta.columnsOf(r), maxListedColumns/len(known))))
	}
	for _, r := range known {
		if len(m.meta.columnsOf(r)) > maxListedColumns/len(known) {
			parts = append(parts, fmt.Sprintf("full list: mbx schema TABLE --database %d", db))
			break
		}
	}
	return strings.Join(parts, "; ")
}

func boundedList(names []string, limit int) string {
	if len(names) <= limit {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:limit], ", "), len(names)-limit)
}

// similarNames picks the names closest to want, best first. A candidate may
// carry a "table." prefix, which is not compared.
func similarNames(want string, candidates []string) []string {
	type scored struct {
		name  string
		score int
	}
	want = strings.ToLower(want)
	limit := len(want) / 3
	if limit == 0 {
		limit = 1
	}
	var found []scored
	for _, name := range candidates {
		_, bare := splitQualified(strings.ToLower(name))
		score := editDistance(want, bare)
		if score > limit {
			// One name inside the other: total in total_paid.
			if len(want) < 3 || len(bare) < 3 || !strings.Contains(bare, want) && !strings.Contains(want, bare) {
				continue
			}
			score = limit + 1
		}
		found = append(found, scored{name, score})
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].score < found[j].score })
	var out []string
	for _, f := range found {
		if len(out) < maxSimilarNames && !containsFold(out, f.name) {
			out = append(out, f.name)
		}
	}
	return out
}

// editDistance is Levenshtein's, with a swap of two neighbours as one edit.
func editDistance(a, b string) int {
	x, y := []rune(a), []rune(b)
	var before []int
	prev := make([]int, len(y)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(x); i++ {
		cur := make([]int, len(y)+1)
		cur[0] = i
		for j := 1; j <= len(y); j++ {
			cost := 1
			if x[i-1] == y[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && x[i-1] == y[j-2] && x[i-2] == y[j-1] {
				cur[j] = min(cur[j], before[j-2]+1)
			}
		}
		before, prev = prev, cur
	}
	return prev[len(y)]
}
