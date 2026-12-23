package commands

// A small reader of SELECT statements, used only to explain an "unknown
// column" error: which tables was the name looked for in? It knows query
// blocks, FROM/JOIN lists, aliases, CTEs, derived tables and correlated
// subqueries. It is not a SQL parser: whatever it does not understand makes
// parseSQLScopes give up, and the caller then says only what the database said.

import "strings"

type sqlTokKind int

const (
	tokIdent sqlTokKind = iota
	tokQuotedIdent
	tokString
	tokNumber
	tokPunct
)

type sqlTok struct {
	kind sqlTokKind
	text string
}

// is reports whether the token is the given unquoted keyword or punctuation.
func (t sqlTok) is(word string) bool {
	return (t.kind == tokIdent || t.kind == tokPunct) && strings.EqualFold(t.text, word)
}

func (t sqlTok) isAny(words map[string]bool) bool {
	return t.kind == tokIdent && words[strings.ToUpper(t.text)]
}

func (t sqlTok) isName() bool { return t.kind == tokIdent || t.kind == tokQuotedIdent }

func isWordByte(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// tokenizeSQL drops comments and string contents. ok is false on an
// unterminated literal and on constructs whose meaning depends on the server
// (MySQL executable comments) or that are not worth reading (dollar quoting).
func tokenizeSQL(sql string, postgres bool) (toks []sqlTok, ok bool) {
	for i := 0; i < len(sql); {
		c := sql[i]
		rest := sql[i:]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			i++
		case strings.HasPrefix(rest, "--") && (postgres || len(rest) == 2 || rest[2] <= ' '), c == '#' && !postgres:
			nl := strings.IndexByte(rest, '\n')
			if nl < 0 {
				return toks, true
			}
			i += nl + 1
		case strings.HasPrefix(rest, "/*"):
			if strings.HasPrefix(rest, "/*!") || strings.HasPrefix(rest, "/*M!") {
				return nil, false
			}
			end := strings.Index(rest[2:], "*/")
			if end < 0 {
				return nil, false
			}
			i += end + 4
		case c == '\'' || c == '"' || c == '`':
			// Backslash escapes: MySQL strings, and E'...' in Postgres.
			escapes := c != '`' && !postgres
			if postgres && c == '\'' && i > 0 && (sql[i-1] == 'e' || sql[i-1] == 'E') {
				escapes = true
			}
			text, n := readQuoted(rest, escapes)
			if n == 0 {
				return nil, false
			}
			kind := tokString
			if c == '`' || c == '"' && postgres {
				kind = tokQuotedIdent
			}
			toks = append(toks, sqlTok{kind, text})
			i += n
		case c == '$' && postgres:
			return nil, false
		case isWordByte(c):
			j := i
			digits := true
			for j < len(sql) && isWordByte(sql[j]) {
				digits = digits && sql[j] >= '0' && sql[j] <= '9'
				j++
			}
			kind := tokIdent
			if digits {
				kind = tokNumber
			}
			toks = append(toks, sqlTok{kind, sql[i:j]})
			i = j
		default:
			toks = append(toks, sqlTok{tokPunct, string(c)})
			i++
		}
	}
	return toks, true
}

// readQuoted reads a quoted run starting at s[0]; n is 0 when it never ends.
func readQuoted(s string, escapes bool) (text string, n int) {
	q := s[0]
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch {
		case escapes && s[i] == '\\' && i+1 < len(s):
			i++
			b.WriteByte(s[i])
		case s[i] == q && i+1 < len(s) && s[i+1] == q:
			b.WriteByte(q)
			i++
		case s[i] == q:
			return b.String(), i + 1
		default:
			b.WriteByte(s[i])
		}
	}
	return "", 0
}

type relKind int

const (
	relTable   relKind = iota
	relCTE             // a WITH name
	relDerived         // a subquery or table function in FROM
)

// sqlRelation is one entry of a FROM list.
type sqlRelation struct {
	kind   relKind
	schema string
	name   string // "" for a derived table
	alias  string
	pos    int // token index, to tell what an ON clause can already see
}

// answersTo reports whether qualifier.column can mean this relation.
func (r *sqlRelation) answersTo(qualifier string) bool {
	if r.alias != "" {
		return strings.EqualFold(r.alias, qualifier)
	}
	return strings.EqualFold(r.name, qualifier)
}

func (r *sqlRelation) tableName() string {
	if r.schema != "" {
		return r.schema + "." + r.name
	}
	return r.name
}

// sqlBlock is one SELECT with its own FROM list.
type sqlBlock struct {
	outer            *sqlBlock // names not found here are looked for there
	rels             []*sqlRelation
	start, end       int
	fromPos, fromEnd int // token range of the FROM section; -1 without FROM
	orderPos         int // position of ORDER BY; -1 without
	setOperand       bool
	aliases          map[string]bool // output aliases, lower-case
}

// visibleAt lists the block's own relations a name at token pos can use:
// inside FROM (ON, LATERAL) only those already joined.
func (b *sqlBlock) visibleAt(pos int) []*sqlRelation {
	if pos < b.fromPos || pos >= b.fromEnd {
		return b.rels
	}
	var out []*sqlRelation
	for _, r := range b.rels {
		if r.pos < pos {
			out = append(out, r)
		}
	}
	return out
}

type sqlScopes struct {
	toks    []sqlTok
	match   []int       // index of the closing parenthesis, by opening one
	blockOf []*sqlBlock // the innermost block each token belongs to
	direct  []bool      // the token is not inside parentheses of its block
	notRef  []bool      // the token names a relation, an alias or a CTE
	rels    []*sqlRelation
	ctes    []string
	failed  bool
}

func wordSet(words string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(words) {
		out[w] = true
	}
	return out
}

var (
	sqlSetOps  = wordSet("UNION INTERSECT EXCEPT MINUS")
	sqlFromEnd = wordSet("WHERE GROUP HAVING ORDER LIMIT WINDOW FOR INTO LOCK PROCEDURE QUALIFY FETCH OFFSET")
	// Words that may follow a table and so are not its alias.
	sqlNotAlias = wordSet("WHERE GROUP HAVING ORDER LIMIT WINDOW FOR INTO LOCK PROCEDURE QUALIFY FETCH OFFSET " +
		"JOIN LEFT RIGHT FULL INNER OUTER CROSS NATURAL STRAIGHT_JOIN ON USING USE FORCE IGNORE PARTITION TABLESAMPLE WITH")
	// Words after which a name is an operand, not an implicit alias.
	sqlOperators = wordSet("AND OR NOT XOR LIKE ILIKE RLIKE REGEXP SIMILAR TO IN IS BETWEEN DIV MOD BINARY ESCAPE COLLATE " +
		"CASE WHEN THEN ELSE SELECT DISTINCT ALL BY INTERVAL FROM WHERE ON HAVING STRAIGHT_JOIN SQL_NO_CACHE SQL_CALC_FOUND_ROWS")
)

// parseSQLScopes returns nil for anything but one SELECT (or WITH ... SELECT)
// statement it fully follows.
func parseSQLScopes(sql string, postgres bool) *sqlScopes {
	toks, ok := tokenizeSQL(sql, postgres)
	if !ok {
		return nil
	}
	for len(toks) > 0 && toks[len(toks)-1].is(";") {
		toks = toks[:len(toks)-1]
	}
	s := &sqlScopes{
		toks: toks, match: make([]int, len(toks)), blockOf: make([]*sqlBlock, len(toks)),
		direct: make([]bool, len(toks)), notRef: make([]bool, len(toks)),
	}
	var open []int
	for i, t := range toks {
		switch {
		case t.is(";"):
			return nil
		case t.is("("):
			open = append(open, i)
		case t.is(")"):
			if len(open) == 0 {
				return nil
			}
			s.match[open[len(open)-1]] = i
			open = open[:len(open)-1]
		}
	}
	if len(open) > 0 {
		return nil
	}
	start := 0
	for start < len(toks) && (toks[start].is("EXPLAIN") || toks[start].is("ANALYZE")) {
		start++
	}
	s.query(start, len(toks), nil, nil)
	if s.failed {
		return nil
	}
	return s
}

func (s *sqlScopes) at(i, end int, word string) bool { return i < end && s.toks[i].is(word) }

// isSubquery reports whether the parentheses opened at i hold a query and
// nothing else: not ((SELECT 1) + x), nor ((SELECT 1) a JOIN b).
func (s *sqlScopes) isSubquery(i int) bool {
	end := s.match[i]
	i++
	for s.at(i, end, "(") {
		next := s.match[i] + 1
		if next < end && !s.toks[next].isAny(sqlSetOps) && !s.toks[next].isAny(sqlFromEnd) {
			return false
		}
		i++
	}
	return s.at(i, end, "SELECT") || s.at(i, end, "WITH")
}

// query reads [WITH ...] select [UNION select ...] in toks[i:end].
func (s *sqlScopes) query(i, end int, outer *sqlBlock, ctes []string) {
	if s.at(i, end, "WITH") {
		i++
		recursive := s.at(i, end, "RECURSIVE")
		if recursive {
			i++
		}
		for {
			if i >= end || !s.toks[i].isName() {
				s.failed = true
				return
			}
			name := s.toks[i].text
			s.ctes = append(s.ctes, name)
			s.notRef[i] = true
			i++
			if s.at(i, end, "(") { // column list
				for j := i; j < s.match[i]; j++ {
					s.notRef[j] = true
				}
				i = s.match[i] + 1
			}
			for s.at(i, end, "AS") || s.at(i, end, "NOT") || s.at(i, end, "MATERIALIZED") {
				i++
			}
			if !s.at(i, end, "(") {
				s.failed = true
				return
			}
			// The full slice expression keeps each list private.
			withSelf := append(ctes[:len(ctes):len(ctes)], name)
			visible := ctes
			if recursive {
				visible = withSelf
			}
			s.query(i+1, s.match[i], outer, visible)
			ctes = withSelf
			i = s.match[i] + 1
			if !s.at(i, end, ",") {
				break
			}
			i++
		}
	}
	var cuts []int
	for j := i; j < end; j++ {
		if s.toks[j].is("(") {
			j = s.match[j]
		} else if s.toks[j].isAny(sqlSetOps) {
			cuts = append(cuts, j)
		}
	}
	setOperand := len(cuts) > 0
	for _, cut := range append(cuts, end) {
		if s.at(i, cut, "ALL") || s.at(i, cut, "DISTINCT") {
			i++
		}
		switch {
		case s.at(i, cut, "("):
			// What follows the parentheses (ORDER BY on the whole union)
			// belongs to no block.
			s.query(i+1, s.match[i], outer, ctes)
		case s.at(i, cut, "SELECT"):
			s.block(i, cut, outer, ctes, setOperand)
		default:
			s.failed = true
		}
		if s.failed {
			return
		}
		i = cut + 1
	}
}

func (s *sqlScopes) block(i, end int, outer *sqlBlock, ctes []string, setOperand bool) {
	b := &sqlBlock{outer: outer, start: i, end: end, fromPos: -1, fromEnd: -1, orderPos: -1, setOperand: setOperand, aliases: map[string]bool{}}
	for j := i; j < end; j++ {
		if s.toks[j].is("(") {
			j = s.match[j]
			continue
		}
		t := s.toks[j]
		switch {
		case t.is("FROM") && b.fromPos < 0 && !s.isDistinctFrom(j):
			b.fromPos, b.fromEnd = j, end
		case b.fromPos >= 0 && b.fromEnd == end && t.isAny(sqlFromEnd):
			b.fromEnd = j
		case b.fromPos >= 0 && b.fromEnd < end && (t.is("JOIN") || t.is("STRAIGHT_JOIN")):
			// A join after what looked like the end of FROM: misread.
			s.failed = true
			return
		}
		if t.is("ORDER") {
			b.orderPos = j
		}
	}
	selectEnd := end
	if b.fromPos >= 0 {
		selectEnd = b.fromPos
	}
	s.expr(i, selectEnd, b, ctes, true)
	s.collectAliases(b, selectEnd)
	if b.fromPos >= 0 {
		s.from(b.fromPos+1, b.fromEnd, b, ctes, true)
		s.expr(b.fromEnd, end, b, ctes, true)
	}
}

// isDistinctFrom recognises the operator IS [NOT] DISTINCT FROM.
func (s *sqlScopes) isDistinctFrom(j int) bool {
	return j >= 2 && s.toks[j-1].is("DISTINCT") && (s.toks[j-2].is("IS") || s.toks[j-2].is("NOT"))
}

// expr gives the tokens to block b and descends into subqueries.
func (s *sqlScopes) expr(i, end int, b *sqlBlock, ctes []string, direct bool) {
	for ; i < end; i++ {
		s.blockOf[i], s.direct[i] = b, direct
		if !s.toks[i].is("(") {
			continue
		}
		if s.isSubquery(i) {
			s.query(i+1, s.match[i], b, ctes)
		} else {
			s.expr(i+1, s.match[i], b, ctes, false)
		}
		i = s.match[i]
	}
}

// collectAliases records output aliases, written with AS or without.
func (s *sqlScopes) collectAliases(b *sqlBlock, selectEnd int) {
	for k := b.start + 1; k < selectEnd; k++ {
		t, prev := s.toks[k], s.toks[k-1]
		if !s.direct[k] || s.blockOf[k] != b || !t.isName() && t.kind != tokString {
			continue
		}
		explicit := prev.is("AS")
		last := k+1 == selectEnd || s.toks[k+1].is(",")
		implicit := last && t.isName() && (prev.is(")") || prev.kind != tokPunct && !prev.isAny(sqlOperators))
		if explicit || implicit {
			b.aliases[strings.ToLower(t.text)] = true
			s.notRef[k] = true
		}
	}
}

// from reads a FROM list: factors separated by commas and joins, with
// conditions and index hints between them.
func (s *sqlScopes) from(i, end int, b *sqlBlock, ctes []string, direct bool) {
	expect := true
	for i < end && !s.failed {
		if expect {
			i = s.factor(i, end, b, ctes)
			expect = false
			continue
		}
		t := s.toks[i]
		s.blockOf[i], s.direct[i] = b, direct
		if t.is(",") || t.is("JOIN") || t.is("STRAIGHT_JOIN") {
			expect = true
		}
		if t.is("(") {
			s.expr(i, s.match[i]+1, b, ctes, direct)
			i = s.match[i]
		}
		i++
	}
	if expect {
		s.failed = true
	}
}

// factor reads one table, derived table, table function or parenthesised join.
func (s *sqlScopes) factor(i, end int, b *sqlBlock, ctes []string) int {
	rel := &sqlRelation{kind: relDerived, pos: i}
	lateral := s.at(i, end, "LATERAL")
	if lateral {
		i++
	}
	if s.at(i, end, "ONLY") && i+1 < end && s.toks[i+1].isName() {
		i++
	}
	switch {
	case s.at(i, end, "(") && s.isSubquery(i):
		outer := b.outer
		if lateral {
			outer = b
		}
		s.query(i+1, s.match[i], outer, ctes)
		i = s.match[i] + 1
	case s.at(i, end, "(") && s.at(i+1, end, "VALUES"):
		s.expr(i, s.match[i]+1, b, ctes, false)
		i = s.match[i] + 1
	case s.at(i, end, "("):
		s.from(i+1, s.match[i], b, ctes, false)
		return s.match[i] + 1
	case i < end && s.toks[i].isName():
		parts := []string{s.toks[i].text}
		s.notRef[i] = true
		for i+2 < end && s.toks[i+1].is(".") && s.toks[i+2].kind != tokPunct {
			i += 2
			s.notRef[i] = true
			parts = append(parts, s.toks[i].text)
		}
		i++
		if s.at(i, end, "(") { // table function: its columns are unknown
			s.expr(i, s.match[i]+1, b, ctes, false)
			i = s.match[i] + 1
			rel.alias = parts[len(parts)-1]
			break
		}
		rel.kind, rel.name = relTable, parts[len(parts)-1]
		if len(parts) > 1 {
			rel.schema = parts[len(parts)-2]
		} else {
			for _, c := range ctes {
				if strings.EqualFold(c, rel.name) {
					rel.kind = relCTE
				}
			}
		}
		if s.at(i, end, "PARTITION") && s.at(i+1, end, "(") {
			i = s.match[i+1] + 1
		}
	default:
		s.failed = true
		return end
	}
	explicit := s.at(i, end, "AS")
	if explicit {
		i++
	}
	if i < end && (s.toks[i].kind == tokQuotedIdent || s.toks[i].kind == tokIdent && !s.toks[i].isAny(sqlNotAlias) || explicit && s.toks[i].kind == tokString) {
		rel.alias = s.toks[i].text
		s.notRef[i] = true
		i++
		if s.at(i, end, "(") { // renamed columns: real names no longer apply
			if rel.kind == relTable {
				rel.kind = relDerived
			}
			i = s.match[i] + 1
		}
	} else if explicit {
		s.failed = true
	}
	b.rels = append(b.rels, rel)
	s.rels = append(s.rels, rel)
	return i
}

// references finds where the statement uses name (qualifier "" when the
// database reported a bare name).
func (s *sqlScopes) references(qualifier, name string) []int {
	var out []int
	for k, t := range s.toks {
		if !t.isName() || !strings.EqualFold(t.text, name) || s.notRef[k] {
			continue
		}
		if k+1 < len(s.toks) && (s.toks[k+1].is(".") || s.toks[k+1].is("(")) {
			continue
		}
		var prev sqlTok
		if k > 0 {
			prev = s.toks[k-1]
		}
		switch {
		case qualifier != "":
			if !prev.is(".") || k < 2 || !strings.EqualFold(s.toks[k-2].text, qualifier) {
				continue
			}
		case prev.is(".") || prev.is("AS") || prev.is("@") || prev.is(":"):
			continue
		}
		out = append(out, k)
	}
	return out
}
