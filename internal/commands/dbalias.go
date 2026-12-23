package commands

// Named databases, resolved against the live GET /api/database. Ids change when
// a database is added again, so an alias in config.toml stores a name: a retired
// or renamed database then fails with the live list instead of resolving to a
// wrong id.

import (
	"fmt"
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

// matchDB finds the database a --database name stands for within a live
// GET /api/database listing. Pure (no network) — directly table-testable.
//
// A configured alias is looked up by its configured name, and only by that;
// any other value is taken as a live database name. Names compare
// case-insensitively and must match exactly one database, otherwise the
// lookup fails with the live list.
func matchDB(value string, configured map[string]config.Database, dbs []dbEntry) (dbEntry, error) {
	want, ok := configured[strings.ToLower(value)]
	if !ok {
		want = config.Database{Name: value}
	}
	var found []dbEntry
	for _, d := range dbs {
		if strings.EqualFold(d.Name, want.Name) && (want.Engine == "" || strings.EqualFold(d.Engine, want.Engine)) {
			found = append(found, d)
		}
	}
	if len(found) == 1 {
		return found[0], nil
	}
	target := fmt.Sprintf("name %q", want.Name)
	if want.Engine != "" {
		target += fmt.Sprintf(", engine %q", want.Engine)
	}
	if len(found) > 1 {
		return dbEntry{}, fmt.Errorf("--database %q is ambiguous: %d live databases have %s; use a numeric id or set engine in [databases.%s] — live databases: %s", value, len(found), target, strings.ToLower(value), formatDBList(dbs))
	}
	return dbEntry{}, fmt.Errorf("--database %q not found: no live database has %s; use a numeric id, a name from 'mbx databases list', or an alias set as [databases.%s] in config.toml ('mbx config path') — live databases: %s", value, target, strings.ToLower(value), formatDBList(dbs))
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

// resolveDBNameLive resolves a --database name against the live listing. The
// config is read first, so a broken file is reported before any request.
func resolveDBNameLive(c *client.Client, value string) (dbEntry, error) {
	configured, err := config.LoadDatabases()
	if err != nil {
		return dbEntry{}, err
	}
	dbs, err := liveDBList(c)
	if err != nil {
		return dbEntry{}, fmt.Errorf("fetch live database list for --database %q: %w", value, err)
	}
	return matchDB(value, configured, dbs)
}

// lookupDB finds a database by id in the live list. Best-effort: ok is false
// on any failure, which must not fail the caller's command.
func lookupDB(c *client.Client, id int) (entry dbEntry, ok bool) {
	dbs, err := liveDBList(c)
	if err != nil {
		return dbEntry{}, false
	}
	for _, d := range dbs {
		if d.ID == id {
			return d, true
		}
	}
	return dbEntry{}, false
}

func lookupDBName(c *client.Client, id int) string {
	d, _ := lookupDB(c, id)
	return d.Name
}
