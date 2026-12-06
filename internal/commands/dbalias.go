package commands

// W3 — named database aliases, resolved live against GET /api/database
// rather than a hardcoded id table. Operators otherwise memorize numeric ids,
// and a wrong --database value is indistinguishable from "no data". Database
// ids churn (a DB gets retired or re-added), so hardcoding alias→id would
// silently break —
// matching on engine+name instead means a retired/renamed DB fails closed
// with "alias not found" and the live DB list, never a guessed id.
//
// The built-in patterns carry no instance-specific names; a project's
// db_aliases (config.toml) override or extend them.

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/client"
	"github.com/nicolasacchi/mbx/internal/config"
)

// dbEntry is the subset of GET /api/database fields the alias matcher needs.
type dbEntry struct {
	ID     int
	Name   string
	Engine string
}

// dbAliasPattern matches a named --database alias by engine + name pattern.
// An empty engine matches any engine; a nil name matches any name.
type dbAliasPattern struct {
	engine string
	name   *regexp.Regexp
}

func (p dbAliasPattern) matches(d dbEntry) bool {
	if p.engine != "" && !strings.EqualFold(p.engine, d.Engine) {
		return false
	}
	return p.name == nil || p.name.MatchString(d.Name)
}

// builtinDBAliases is deliberately NOT an alias→id map — see the package
// doc comment above — and deliberately generic: the patterns describe a
// common naming convention ("Production <anything> Replica", "ClickHouse
// Analytics", Metabase's own "Metabase Internal DB"), not one instance's
// display names. An instance whose names differ, or where a pattern matches
// more than one database, pins the alias under
// [projects.<name>.db_aliases.<alias>] in config.toml (see newDBAliasSet).
var builtinDBAliases = map[string]dbAliasPattern{
	"prod":       {engine: "mysql", name: regexp.MustCompile(`(?i)^production\b.*\breplica$`)},
	"clickhouse": {engine: "clickhouse", name: regexp.MustCompile(`(?i)^clickhouse\s+analytics$`)},
	"ops":        {engine: "mysql", name: regexp.MustCompile(`(?i)^operations\b.*\breplica$`)},
	"internal":   {engine: "postgres", name: regexp.MustCompile(`(?i)^metabase\s+internal\s+db$`)},
}

// builtinDBAliasNames lists the built-in alias names in a stable order for
// error messages.
var builtinDBAliasNames = []string{"prod", "clickhouse", "ops", "internal"}

// dbAliasSet is the effective alias table for one invocation: the built-ins
// merged with the selected project's db_aliases. A configured alias with a
// built-in's name replaces it; any other name adds a new alias. Alias names
// are matched case-insensitively.
type dbAliasSet struct {
	patterns map[string]dbAliasPattern
	names    []string // built-ins first, then configured-only names, sorted
	project  string   // selected config project, "" when none — for messages
}

// newDBAliasSet builds the effective alias table. creds may be nil (built-ins
// only). config.Load already rejects a db_aliases name that is not a valid
// regexp, so the error return only fires for credentials built by hand.
func newDBAliasSet(creds *config.Credentials) (*dbAliasSet, error) {
	set := &dbAliasSet{
		patterns: make(map[string]dbAliasPattern, len(builtinDBAliases)),
		names:    append([]string(nil), builtinDBAliasNames...),
	}
	for name, pat := range builtinDBAliases {
		set.patterns[name] = pat
	}
	if creds == nil {
		return set, nil
	}
	set.project = creds.ProjectName

	configured := make([]string, 0, len(creds.DBAliases))
	for name := range creds.DBAliases {
		configured = append(configured, name)
	}
	sort.Strings(configured) // deterministic if two keys differ only in case
	var added []string
	for _, name := range configured {
		a := creds.DBAliases[name]
		key := strings.ToLower(name)
		pat := dbAliasPattern{engine: a.Engine}
		if a.Name != "" {
			re, err := a.NameRegexp()
			if err != nil {
				return nil, validationErrorf("db_aliases.%s: name %q is not a valid regexp: %v", name, a.Name, err)
			}
			pat.name = re
		}
		if _, exists := set.patterns[key]; !exists {
			added = append(added, key)
		}
		set.patterns[key] = pat
	}
	sort.Strings(added)
	set.names = append(set.names, added...)
	return set, nil
}

// has reports whether alias is a recognized alias name.
func (s *dbAliasSet) has(alias string) bool {
	_, ok := s.patterns[strings.ToLower(alias)]
	return ok
}

// configSection is where to pin alias in config.toml, for error messages.
func (s *dbAliasSet) configSection(alias string) string {
	project := s.project
	if project == "" {
		project = "<name>"
	}
	return fmt.Sprintf("[projects.%s.db_aliases.%s]", project, strings.ToLower(alias))
}

// unknownErr reports a --database value that isn't a recognized alias name
// at all — distinct from a recognized alias with no live match. Shared so
// the message is identical whether the check runs before (resolveDBAliasLive,
// no network needed) or during (match, given an already-fetched listing)
// live resolution.
func (s *dbAliasSet) unknownErr(alias string) error {
	return validationErrorf("unknown --database value %q (known aliases: %s; or a numeric id)", alias, strings.Join(s.names, ", "))
}

// match finds the dbEntry a named alias resolves to within a live
// GET /api/database listing. Pure (no network) — directly table-testable.
//
// Fails closed both ways: no live database matching is "not found", and more
// than one matching is "ambiguous" — never a guess. The built-in patterns
// are generic, so an instance with, say, two "Production … Replica" MySQL
// databases is told to pick one rather than silently getting the first.
func (s *dbAliasSet) match(alias string, dbs []dbEntry) (dbEntry, error) {
	pat, ok := s.patterns[strings.ToLower(alias)]
	if !ok {
		return dbEntry{}, s.unknownErr(alias)
	}
	var matches []dbEntry
	for _, d := range dbs {
		if pat.matches(d) {
			matches = append(matches, d)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return dbEntry{}, validationErrorf("alias %q not found; run 'mbx databases list' — live databases: %s — pass a numeric id, or define the alias under %s in config.toml",
			alias, formatDBList(dbs), s.configSection(alias))
	default:
		return dbEntry{}, validationErrorf("alias %q is ambiguous: it matches %d live databases (%s) — pass a numeric id (e.g. --database %d), or pin the alias under %s in config.toml",
			alias, len(matches), formatDBList(matches), matches[0].ID, s.configSection(alias))
	}
}

func formatDBList(dbs []dbEntry) string {
	parts := make([]string, 0, len(dbs))
	for _, d := range dbs {
		parts = append(parts, fmt.Sprintf("%d=%s(%s)", d.ID, d.Name, d.Engine))
	}
	return strings.Join(parts, ", ")
}

// --- live listing, cached per-process: one CLI invocation is one process,
// so a sync.Once is enough to satisfy "cache the listing per-invocation"
// without adding a TTL/expiry concept that a one-shot CLI never needs. ---

var (
	dbListOnce  sync.Once
	dbListCache []dbEntry
	dbListErr   error
)

// liveDBList fetches GET /api/database once per process and reuses the
// result for every alias resolution / echo-name lookup in the same
// invocation.
func liveDBList(c *client.Client) ([]dbEntry, error) {
	dbListOnce.Do(func() {
		dbListCache, dbListErr = fetchDBList(c)
	})
	return dbListCache, dbListErr
}

func fetchDBList(c *client.Client) ([]dbEntry, error) {
	resp, err := c.Get(ctxBg(), "/api/database", nil)
	if err != nil {
		return nil, err
	}
	data := resp
	if d := gjson.GetBytes(resp, "data"); d.IsArray() {
		data = []byte(d.Raw)
	}
	var entries []dbEntry
	gjson.ParseBytes(data).ForEach(func(_, v gjson.Result) bool {
		entries = append(entries, dbEntry{
			ID:     int(v.Get("id").Int()),
			Name:   v.Get("name").String(),
			Engine: v.Get("engine").String(),
		})
		return true
	})
	return entries, nil
}

// resolveDBAliasLive resolves a named alias (built-in, or configured in the
// selected project's db_aliases) against the live listing. Rejects an alias
// name that isn't recognized at all BEFORE fetching — otherwise a plain typo
// while Metabase happens to be unreachable gets misreported as a
// network/fetch error instead of the real "unknown alias".
func resolveDBAliasLive(c *client.Client, creds *config.Credentials, alias string) (dbEntry, error) {
	set, err := newDBAliasSet(creds)
	if err != nil {
		return dbEntry{}, err
	}
	if !set.has(alias) {
		return dbEntry{}, set.unknownErr(alias)
	}
	dbs, err := liveDBList(c)
	if err != nil {
		return dbEntry{}, fmt.Errorf("fetch live database list for alias %q: %w", alias, err)
	}
	return set.match(alias, dbs)
}

// lookupDBName resolves a numeric database id to its live display name —
// best-effort, empty string on any failure (a cosmetic echo must never fail
// the caller's command).
func lookupDBName(c *client.Client, id int) string {
	return lookupDB(c, id).Name
}

// lookupDB resolves a numeric database id to its live entry (name, engine) —
// best-effort, a zero dbEntry on any failure. Costs one GET /api/database
// unless the listing is already cached for this process.
func lookupDB(c *client.Client, id int) dbEntry {
	dbs, err := liveDBList(c)
	if err != nil {
		return dbEntry{}
	}
	for _, d := range dbs {
		if d.ID == id {
			return d
		}
	}
	return dbEntry{}
}
