# mbx

Read-and-write CLI for the [Metabase API](https://www.metabase.com/docs/latest/api-documentation). Go, single binary, JSON output, gjson `--jq` filters, opinionated `--database 2` default (override per project with `default_db` or via `MBX_DEFAULT_DB`), dynamic card aliases.

**Status**: 37 leaf commands across 15 top-level groups (`mbx --help` is the source of truth for this count — it drifted from earlier "32 commands / 12 groups" wording as Waves 2-5 added subcommands without the banner catching up each time). Current behaviour in brief: credentials resolve as a unit — `--project` takes URL, keys and default database from one project block and ignores the `METABASE_*` environment, and an API key is never sent to a URL other than the one it was configured with (see [Authentication](#authentication)). Every failing command prints one JSON error envelope line on stderr (`{"error":{"kind":…,"message":…}}`), and a query that Metabase reports as failed inside an HTTP-202 body is an error on every command that runs one — never an empty result with exit 0. Row-cap truncation markers are exact. Nothing instance-specific is compiled in: database aliases, the audit database, extra schema gotchas and alias seeds come from an optional per-project profile in `config.toml`, with generic built-ins as the default (see [Multi-project config](#multi-project-config)). History: v0.4 (Wave 5 — hygiene & hardening, closing the v0.4 roadmap) generalized the schema-gotcha lint from a hardcoded ordini-only check into a curated `(db, table, column) -> hint` table shared by three surfaces — the SQL-lint stderr warning, the `unknown_column` error-envelope hint, and the `mbx schema --gotchas [table]` command — with entries covering `prodotti` and `coupons` (`pharmacy_product_listings` too) alongside the original `ordini` pair, each verified live on 2026-07-20. `mbx cards metadata <id|alias>` added a one-call "explain this card" shortcut (`GET /api/card/:id/query_metadata`, falling back to a plain card GET on 404). Wave 5 also closed out the May SEC-001/2/3 security backlog: every positional/query-parameter id across the read surface (`databases get`, `tables get`, `collections items`, `dashboards get/cards/related/revisions/add-card/subscriptions`) is validated as a bare non-negative integer before it's spliced into a request (`kind: "validation"`, exit 3, on rejection) instead of being trusted as-is; the `https://`-or-`localhost` URL-scheme guard (`config add`, Wave 2) also covers `LoadCredentials` itself, so a hand-edited config file or a stray `METABASE_URL=http://...` fails fast instead of sailing through; and the two remaining denylist-style sanitizers (`schema`'s table-name splice, `activity`'s `--since` interval splice) were converted from character-stripping to reject-not-strip allowlist regexes. v0.4 (Wave 4) added the first real write surface beyond an empty dashboard: `cards create` (POST a native-SQL saved question) and `dashboards add-card` (attach a card to a dashboard via a mandatory read-modify-write — `PUT /api/dashboard/:id` REPLACES the entire dashcard set, so this never constructs the array from scratch), plus read-only `dashboards subscriptions`. The confirm gate itself was rebuilt on the fleet-shared `clicore/confirm` package: refusing a write exits **6** (`write_locked`) instead of the old bare exit 1, `--yes` is the primary confirmation flag (`--confirm` is an alias, `MBX_CONFIRM=1` works too), and every write command supports `--dry-run` to preview the exact request without sending it. v0.4 (Wave 3) added `kind: "network"`/`"timeout"` to the structured error envelope for transport-layer failures — dial errors, DNS misses, TLS handshake failures, client timeouts — which used to fall through as unclassified `client_error`; in agent mode a `network`-kind failure against a non-local host carries a hint naming `dangerouslyDisableSandbox` as the likely cause. `mbx overview` reports per-database health (`SELECT 1` liveness probe), and `mbx cards execute` appends an unreachable-DB hint on a failure whose database also probes dead. `mbx config doctor` triages connectivity vs. auth by probing `/api/health` before the auth check. v0.3 baseline: HTTP/2 multiplexing, `mbx ordini-kpi` (canonical KPIs without schema-gotcha SQL), structured JSON error envelope (`{kind, message, table, column, hint, db}`), agent-mode row cap (100 rows when `CLAUDECODE=1`), compact JSON output, `--timing` flag, parallel `aliases sync` (5×), bounded `overview` goroutine pool, and streaming `cards export` (no more buffering 100 MB CSVs in RAM). Plus the v0.2 baseline: full MCP-parity read surface + parameterized cards + activity log + card revisions + `dashboards create` (gated).

## Why mbx vs the metabase MCP

When deciding whether to migrate from the `@cognitionai/metabase-mcp-server` MCP to this CLI, three honest things to know:

### 1. Per-HTTP-call wire time is roughly tied

Both go to the same Metabase instance. The dominant cost is the HTTPS round-trip (~100–500 ms depending on query). The MCP reuses a persistent Node.js process so it skips Go's cold-start (~30–50 ms); `mbx` skips the JSON-RPC double-encoding and Node.js wrapper logic. Net: **within ±100 ms on a single call**. If anything, MCP can be marginally faster per call once already running.

So if you're measuring "how long until the bytes return", they're a wash.

### 2. Session-init: mbx wins by 1–3 s, paid every session restart

```
.mcp.json → Claude Code spawns: npx -y @cognitionai/metabase-mcp-server
            ↓
            npx: resolve package → spawn node → load module → MCP handshake
            ↓
            ~1–3 s, paid ONCE per session
```

`mbx` is a single Go binary invoked on demand. Zero session-init cost. Whenever Claude Code restarts (session limits, `/clear`, IDE reconnect), the MCP pays the spawn cost again; `mbx` doesn't.

### 3. Token / context cost: mbx wins by ~50–100×

This is the real win for agentic use. Same query — `SELECT COUNT(*) FROM ordini WHERE created_at >= NOW() - INTERVAL 24 HOUR`:

| | MCP response | mbx response |
|---|---|---|
| Bytes | ~3 KB | ~150 B (raw) / ~10 B (`--jq 'rows.0.0'`) |
| Lines | ~90 | 1 |
| Approx tokens | ~750–1000 | ~10–40 |

The MCP returns the integer `1234` wrapped in `data.cols[].fingerprint.global.{distinct-count,nil%}.type.{type/Number}.{min,q1,q3,max,sd,avg}` plus `native_form`, `json_query`, `results_metadata`, `cached`, `started_at`, `database_id`, `average_execution_time`, `status`, `context`, `row_count`, `running_time`. `mbx` returns the integer.

The agent has to *read* every byte the tool returned. Across an agent workflow with 8 Metabase calls, that's ~6–8 K input tokens of noise per run vs ~80–300 with `mbx`. And Claude has to think about every one of those bytes — input-processing time scales with context size, so this shows up as agent latency too.

### 4. Error path: mbx is dramatically cleaner on bad SQL

When SQL references a column that doesn't exist (e.g. `WHERE stato = …` on `ordini` — see `mbx schema ordini`):

| | MCP | mbx |
|---|---|---|
| Lines | ~700 | 4 (database echo, lint warning, JSON envelope, `error:` line) |
| Bytes | ~30 KB | ~0.5 KB |
| Stack traces | 3 (MariaDB → JDBC → Clojure ExceptionInfo) | 0 |
| Pre-emptive warning | none | yes — `warning: ordini.stato — the real status column is 'state' (varchar) — values include 'review', 'in_attesa_corriere', 'annullato', 'spedito', 'consegnato'` |

This matters disproportionately for agent loops that retry-on-error: with the MCP, an iteration eats ~7,000 tokens of stack trace before retrying; with `mbx`, ~150 — and the envelope names the table, the column and the fix. The lint warning often prevents the wrong query from running at all.

### 5. Capabilities mbx has, MCP doesn't

These features simply don't exist via the MCP path:

- **Parameterized cards**: `mbx cards execute funnel --param from_date=2026-05-06 --param to_date=2026-05-08`. Any card whose native SQL declares template-tags (here `from_date`/`to_date`) can be run with overrides; `execute_card` always uses defaults.
- **Activity log**: `mbx activity recent --since "1 hour"`. The REST `/api/activity` endpoint was removed in newer Metabase versions; `mbx` instead reads query-execution history from Metabase's own application database (Postgres), if your instance exposes it as a data source. Which database that is comes from `--database`, else the project's `audit_db` (or `MBX_AUDIT_DB`), else the live `internal` alias — nothing is compiled in.
- **Card revisions**: `mbx cards revisions <id|alias>`. The MCP exposes only dashboard revisions, not card revisions.

### 6. Default `--database 2` + `mbx schema ordini` gotcha note

Encoded institutional knowledge — DB 2 is the default for `query`/`schema`/`tables list`/`playground` (per project: `default_db`); `mbx schema ordini` prints a note that `ordini` has curated gotchas for `stato` and `totale_ordine`, and `mbx schema --gotchas ordini` gives the hints (neither column exists; the real status column is `state`). The MCP requires `database_id` on every call and surfaces no schema gotchas.

### Bottom line

The headline "is mbx faster" depends on what you measure:

- **Raw HTTP latency**: ≈ tied.
- **Session-init**: mbx wins by 1–3 s every restart.
- **Agent-perceived latency** (context to read): mbx wins by ~50–100× per call.
- **Error iteration cost**: mbx wins large on every malformed-SQL retry.
- **Capability**: three mbx-only commands the MCP cannot deliver.

For human use the difference is subtle. For AI-agent use (which is the design target — see `CLAUDE.md`), it compounds quickly across a multi-call slash command.

## Install

```bash
go install github.com/nicolasacchi/mbx/cmd/mbx@latest
```

Or build from source:

```bash
git clone https://github.com/nicolasacchi/mbx.git
cd mbx
make install   # go install — puts mbx into $GOBIN
```

## Quick Start

```bash
# 1. Get a Metabase API key:
#    https://metabase.example.com/admin/settings/authentication/api-keys
# 2. Export env vars (also picked up by direnv)
export METABASE_URL='https://metabase.example.com'
export METABASE_API_KEY='mb_...'

# 3. Verify auth + permissions
mbx config doctor
# or, to write those exports into a named project instead:
mbx config add production --url "$METABASE_URL" --api-key "$METABASE_API_KEY"

# 4. Use it
mbx databases list
mbx query "SELECT COUNT(*) FROM ordini WHERE created_at >= NOW() - INTERVAL 24 HOUR"
mbx schema ordini                          # INFORMATION_SCHEMA + ordini gotcha note
mbx aliases sync                            # populate ~/.config/mbx/aliases.toml
mbx cards execute orders-by-product         # alias-aware
mbx overview                                # parallel: DB list + per-DB health + named cards + auth
```

## Quick recipes

```bash
# 24-hour order volume, non-zero exit on query error (good for health checks)
mbx query "SELECT COUNT(*) AS orders FROM ordini WHERE created_at >= NOW() - INTERVAL 24 HOUR" --jq 'rows.0.0'

# Discover columns before writing SQL — a stderr note flags the ordini.stato/totale_ordine traps
mbx schema ordini

# Dashboard list as projection
mbx dashboards list --jq '#.{id:id,name:name,archived:archived}'

# Search across cards, dashboards, models
mbx search "ordini" --models card --jq 'data.#.{model:model,id:id,name:name}'

# Round-trip-execute every named card to confirm liveness (5-30s)
mbx overview --deep

# Open a query in the Metabase native playground in your browser
xdg-open "$(mbx playground 'SELECT COUNT(*) FROM ordini')"

# Export a saved question as CSV
mbx cards export 53 --format csv > orders_by_product.csv

# v0.2: parameterized card execution (override from_date / to_date template-tags)
mbx cards execute funnel --param from_date=2026-05-01 --param to_date=2026-05-08 --jq 'row_count'

# v0.2: query history — what ran, by whom, in the last hour
# (output is {columns, rows, …}: project the rows by column position)
mbx activity recent --since "1 hour" --limit 25 --jq 'rows.#.{started:0,ms:1,rows:2,by:10,card:9}'

# v0.2: card revisions
mbx cards revisions orders-by-product --jq '#.{when:timestamp,by:user.common_name,what:description}'

# v0.3: canonical ordini KPIs (replaces hand-coded SQL with the schema gotcha)
mbx ordini-kpi --window 24h
mbx ordini-kpi --window 3d --jq '{order_count:order_count,cancelled:cancelled}'

# v0.3: agent-mode row cap (CLAUDECODE=1 → default 100 rows; truncated/row_cap appear
# only when more than 100 rows existed)
CLAUDECODE=1 mbx query "SELECT id FROM ordini" --jq '{count:row_count,cap:row_cap,truncated:truncated}'

# The same cap on a saved question
mbx cards execute orders-by-product --rows 500 --jq '{count:row_count,truncated:truncated}'

# v0.4: server-side 2,000-row display cap, detected heuristically (row_cap_source: "server")
mbx query "SELECT id FROM categories" --rows 0 --jq '{count:row_count,src:row_cap_source}'

# v0.4: --csv routes through the real Metabase export endpoint — bypasses BOTH
# mbx's --rows and Metabase's 2,000-row display cap (no truncated marker possible)
mbx query "SELECT id FROM categories" --csv | wc -l

# v0.4: --csv failures go through the error envelope too — including the
# common case where Metabase's export endpoint returns 200 OK with a JSON
# error body instead of real CSV on bad SQL (used to silently pipe the JSON
# to stdout as if it were CSV and exit 0). The envelope is not the first
# stderr line (the database echo precedes it) — grep for it.
mbx query "SELECT bad_col FROM ordini" --csv 2>&1 >/dev/null | grep '^{"error":'
# {"error":{"kind":"unknown_column","message":"Unknown column 'bad_col' in 'field list'","table":"ordini","column":"bad_col","db":2}}

# v0.4: named --database aliases, resolved live against GET /api/database —
# every resolved invocation echoes "database: <id> (<name>)" to stderr
mbx query "SELECT 1" --database prod         # resolved by engine + name pattern, not a fixed id
mbx query "SELECT 1" --database ops          # keeps working if the database's id changes

# v0.4: canonical GMV — replaces the dead JSON_EXTRACT(google_analytics_measures, ...)
# recipe (that table has since been dropped); windowed on customer_confirm_at
mbx ordini-kpi --window 24h --jq '{orders:order_count,gmv:gmv}'

# v0.4: machine-readable auth doctor for scripts/health checks
mbx config doctor --json --require; echo "exit=$?"   # exit 2 on any auth problem

# v0.4: provision a named project non-interactively (writes ~/.config/mbx/config.toml)
mbx config add production --url https://metabase.example.com --api-key mb_...
mbx config add production --url https://metabase.example.com --api-key mb_... --dry-run   # preview, writes nothing

# Where did each credential come from? (flag / env / project:<name>, keys redacted)
mbx config show

# Use one project as a unit — METABASE_URL / METABASE_API_KEY / MBX_WRITE_API_KEY are ignored
mbx --project staging query "SELECT 1"

# v0.3: structured error envelope (stderr) — for AI agent self-correction loops
mbx query "SELECT * FROM ordini WHERE stato='x'" 2>&1 >/dev/null | grep '^{"error":'
# {"error":{"kind":"unknown_column","message":"Unknown column 'stato' in 'where clause'","table":"ordini","column":"stato","hint":"the real status column is 'state'…","db":2}}

# v0.4: network/timeout failures are classified too (used to be an
# unclassified "client_error") — e.g. a forgotten dangerouslyDisableSandbox
# (the hint is added in agent mode, for a non-local host):
CLAUDECODE=1 mbx query "SELECT 1" 2>&1 >/dev/null | grep '^{"error":'
# {"error":{"kind":"network","message":"…dial tcp …: connect: connection refused","hint":"network failure reaching metabase.example.com — … needs dangerouslyDisableSandbox: true …","db":2}}

# v0.4: per-database health as part of overview
mbx overview --jq 'database_health'
# [{"id":2,"name":"Example Replica","engine":"mysql","ok":true}, ...]

# v0.3: timing
mbx --timing query "SELECT 1"   # stderr: mbx: POST /api/dataset — server=3ms wall=607ms

# v0.4: write refusal without --yes exits 6 (write_locked) — was exit 1 before
mbx dashboards create --name "x"; echo "exit=$?"   # exit=6, no request sent

# v0.4: --dry-run previews the exact request without sending it
mbx cards create --name "orders" --sql "SELECT 1" --database prod --dry-run
# --dry-run: would POST /api/card with body {...}, no changes made

# v0.4: create a saved question from SQL, register a local alias for it
mbx cards create --name "mbx-smoke" --sql "SELECT 1" --database prod --alias mbx-smoke --yes
# {"database_id":2,"id":789,"name":"mbx-smoke"}

# v0.4: attach a card to a dashboard — mandatory read-modify-write under the
# hood (PUT /api/dashboard/:id replaces the WHOLE dashcard set; mbx GETs
# immediately before the PUT and passes every existing card through
# byte-for-byte; the PUT is never retried, and the response is checked for
# every card that was there before). NOT atomic — a concurrent add-card or a
# human editing the dashboard in the UI between the GET and the PUT gets
# silently overwritten; don't run two at once against the same dashboard.
mbx dashboards add-card 42 mbx-smoke --yes
mbx dashboards cards 42   # existing cards are still there — no clobber

# v0.4: list a dashboard's email/Slack subscriptions (GET /api/pulse, the
# real endpoint — /api/dashboard/:id/subscriptions does not exist)
mbx dashboards subscriptions 42

# v0.4 Wave 5: curated (db, table, column) gotcha table — no network call
mbx schema --gotchas               # every entry (built-in + the project's own)
mbx schema --gotchas coupons       # filtered to one table

# v0.4 Wave 5: one-call card metadata (fields + database + table), with a
# plain-card fallback if query_metadata 404s
mbx cards metadata orders-by-product

# v0.4 Wave 5: a non-numeric positional id is rejected client-side, exit 3 —
# no request is sent (SEC-002)
mbx databases get "1;DROP"; echo "exit=$?"   # exit=3, no GET issued

# v0.4 Wave 5: config add / LoadCredentials both enforce the https-or-local
# scheme guard (SEC-001) — this used to only fire on `config add`
mbx config add x --url ftp://metabase.example --api-key mb_...; echo "exit=$?"   # exit=3

# Local file writes honour --dry-run too
mbx aliases sync --dry-run                      # runs the searches, writes nothing
mbx aliases set orders --card-id 53 --dry-run   # prints the mapping, writes nothing
```

## Top-level command groups

| Group | Purpose |
|---|---|
| `config` | `doctor` (`--json`, `--require`), `show` (resolved credentials + where each came from), `path`, `add` (v0.4; `--dry-run` previews) — verify auth, report key permissions, provision a named project |
| `query` | execute native SQL against any database (default: the project's default database, 2 unless configured); `--rows` caps exactly; `--csv` streams the real export endpoint (uncapped) |
| `schema` | INFORMATION_SCHEMA shortcut + a note when the table has curated gotchas; **`--gotchas [table]`** (v0.4 Wave 5) prints the `(db, table, column) -> hint` table instead — no network call |
| `databases` | list / get (id validated as a bare non-negative integer, v0.4 Wave 5) |
| `tables` | list (filtered by `--database`) / get (returns full field metadata; id validated, v0.4 Wave 5) |
| `cards` | list / get / execute (`--param`, `--rows`) / export (`--param`) / dashboards / revisions / **create** (v0.4, gated) / **metadata** (v0.4 Wave 5 — query_metadata with plain-card fallback on 404) (alias-aware); `execute` failures get an unreachable-DB hint when the card's own database also probes dead (v0.4) |
| `dashboards` | list / get / cards / related / revisions / **create** (gated) / **add-card** (v0.4, gated — mandatory read-modify-write) / **subscriptions** (v0.4, read-only); `get`/`cards`/`related`/`revisions`/`add-card`/`subscriptions` all validate their id args (v0.4 Wave 5) |
| `activity` | recent — query-execution history via Metabase's application database (when exposed as a data source; resolved from `--database`, `audit_db`/`MBX_AUDIT_DB`, or the live `internal` alias); `--since` validated against an allowlist regex (v0.4 Wave 5, was denylist character-stripping) |
| `collections` | list / items (id validated, v0.4 Wave 5) |
| `search` | content search across cards / dashboards / collections / models |
| `users` | list |
| `aliases` | list / sync (seeds from the project's `alias_seeds`, else built-in; `--dry-run`) / **set** (v0.4, manual local register, no network; `--dry-run`) — user-controlled card-name → ID mappings (v0.3: parallel sync — 5× faster) |
| `playground` | build a native-query playground URL with the SQL pre-filled |
| `overview` | parallel snapshot — DBs + per-DB health (v0.4) + named cards + auth (<2 s); exits non-zero when the auth check or the database listing failed; v0.3: HTTP/2 multiplexed |
| `ordini-kpi` | canonical ordini KPIs (v0.3) — order_count, unique_buyers, cancelled, latest, as_of, `gmv` (v0.4), window |

## Global flags

| Flag | Default | Notes |
|---|---|---|
| `--url` | env / config | overrides `METABASE_URL` |
| `--api-key` | env / config | overrides `METABASE_API_KEY` |
| `--project` | `default_project` | named project from `~/.config/mbx/config.toml`; when given explicitly the project is used as a unit and the `METABASE_*` / `MBX_WRITE_API_KEY` environment is ignored — see [Authentication](#authentication) |
| `--database` | `2` (or `default_db` / `MBX_DEFAULT_DB`) | `prod`\|`clickhouse`\|`ops`\|`internal`\|`<alias from the project's db_aliases>`\|`<numeric id>` for `query`/`schema`/`tables list`/`playground`/`ordini-kpi`/`cards create`/`activity recent`. Named aliases resolve live against `GET /api/database` — see [Database aliases](#database-aliases) |
| `--json` | (auto) | force JSON output (default on pipe) |
| `--jq <expr>` | none | gjson filter (NOT real jq — see below) |
| `--yes` | false | required for write commands (`dashboards create`/`add-card`, `cards create`); `--confirm` is an alias (same var), `MBX_CONFIRM=1` env also works |
| `--dry-run` | false | preview a write (an API request's method/path/body, or a local file write by `config add`/`aliases set`/`aliases sync`) without performing it — exits 0, no `--yes` needed |
| `--timeout` | `60s` | HTTP timeout (Metabase queries can be slow) |
| `--verbose`, `-v` | false | log HTTP requests to stderr |
| `--compact` | false | force compact JSON output (auto when `CLAUDECODE=1`) |
| `--timing` | false | log per-call wall + server `running_time` to stderr |
| `--rows` | 0 | client row cap on `mbx query` and `mbx cards execute` (not a global flag; auto-100 when `CLAUDECODE=1`); `--rows 0` disables. Independent of Metabase's own 2,000-row server display cap — see [Row caps](#row-caps) |

## Row caps

`mbx query` can hit two independent, unrelated caps — the simplified JSON output distinguishes them via `row_cap_source`:

| Source | What it is | Trigger | Escape hatch |
|---|---|---|---|
| `client` | mbx's own `--rows` flag (or the agent-mode default of 100) | a cap `N` applied and the query had **more than** `N` rows | `--rows 0` |
| `server` | Metabase's own display-time truncation on unconstrained `POST /api/dataset` queries | no client cap applied (`--rows 0` / unset outside agent mode) and the result came back at exactly 2,000 rows | `--csv` (real export, uncapped), `LIMIT`/`OFFSET` pagination, or aggregation |

The client marker is **exact**: with a cap `N`, mbx asks Metabase for `N+1` rows, returns at most `N`, and sets `truncated: true`, `row_cap: N`, `row_cap_source: "client"` only when the extra row came back. A result of exactly `N` rows is complete and is not marked. `row_count` is always the number of rows returned. (`--raw` asks for exactly `N` and prints Metabase's response untouched, so it carries no marker.) `mbx cards execute --rows N` applies the same cap and the same markers to a saved question's result.

The server-side marker is **heuristic and intentionally pessimistic**: a genuine 2,000-row result is indistinguishable from a truncated one, so mbx flags both and the stderr warning says "may be server-truncated" rather than asserting it. `--csv` bypasses the server cap entirely by routing through Metabase's `/api/dataset/csv` export endpoint (ceiling ~1,048,575 rows) instead of the display-constrained query path — see the v0.4 recipes above.

## Authentication

Credentials are resolved as a unit, so that an API key is only ever sent to the URL it was configured with.

**Without `--project`**, each field takes the first non-empty source:

| Field | Order |
|---|---|
| URL | `--url` flag > `METABASE_URL` > default project's `url` |
| API key | `--api-key` flag > `METABASE_API_KEY` > default project's `api_key` |
| Write key | `MBX_WRITE_API_KEY` > default project's `write_api_key` |

The default project is `default_project` in `~/.config/mbx/config.toml`.

**With `--project P`**, P is used as a unit: URL, keys and default database come from P's block, and `METABASE_URL`, `METABASE_API_KEY` and `MBX_WRITE_API_KEY` are ignored (a `note:` on stderr tells you when they differ from what P supplies). `--url` and `--api-key` still override individually. `--project` with no config file, or naming a project that is not in it, is an error (`kind: "config_error"`, exit 3) — mbx does not fall back to the environment.

**Pairing check.** Before any request is sent, mbx checks that each key goes to the URL it was configured with. A project's key combined with a different `METABASE_URL` or `--url`, or a `METABASE_API_KEY` that is exported together with `METABASE_URL` combined with a different `--url`, is refused (`kind: "config_error"`, exit 3). Pass `--api-key` explicitly for the other URL, or use `--project`. A key that comes without a URL of its own (e.g. `METABASE_API_KEY` exported alone) may be used with a URL from elsewhere. URLs are compared after normalising scheme, host case, default port and trailing slash. If URL and read key are consistent but the write key belongs to another URL, the write key is dropped with a warning (writes then use the read key) rather than failing the command.

**Configuration errors.** A malformed or unreadable `config.toml` is an error that names the file (`kind: "config_error"`, exit 3) — it is not reported as missing credentials. So are an unknown project, an invalid profile entry, and an `MBX_DEFAULT_DB`/`MBX_AUDIT_DB` that is not a positive integer. No URL or API key from any source is `kind: "auth_missing"`, exit 2.

**Default database.** With `--project`: the project's `default_db`, then `MBX_DEFAULT_DB`, then 2. Without `--project`: `MBX_DEFAULT_DB`, then the default project's `default_db`, then 2. Without `--project`, the default project's `default_db` and profile apply only when the resolved URL is that project's `url` — they describe that instance, not whichever host `--url`/`METABASE_URL` points at.

`mbx config show` prints the outcome: the resolved `url`, the redacted keys, `url_source`/`api_key_source`/`write_api_key_source` (`flag`, `env` or `project:<name>`), the selected `project`, any `warnings`, and a `profile` summary.

For mutating commands (`dashboards create`/`add-card`, `cards create`), `mbx` uses the write key when one resolved, falling back to the read key. This lets you provision a separate higher-privilege key for writes. A refused write (no `--yes`/`--confirm`/`MBX_CONFIRM=1`) exits **6** (`write_locked`) — see [Exit codes](#exit-codes) below.

### Exit codes

| Code | Meaning |
|---|---|
| 0 | success (including `--dry-run`) |
| 1 | API or runtime error (network, timeout, 5xx, a query that failed for a non-SQL reason such as a dead database, an unexpected response, a refused redirect) |
| 2 | auth error (401/403, or missing credentials) |
| 3 | validation — a Metabase 400; a SQL mistake (`unknown_column`, `unknown_table`, `invalid_query`); a configuration error (`config_error`); or a client-side rejection before any request is sent: a non-numeric id, a URL scheme guard failure, a usage error (missing/invalid flag, wrong argument count, unknown command), an invalid `--timeout`/`--window`/`--since`/table name/`--format`/`--param`, an unknown or ambiguous `--database` alias, an unknown card alias |
| 4 | not found (404) |
| 5 | rate limited (429) |
| 6 | write refused — `--yes`/`--confirm`/`MBX_CONFIRM=1` not given (v0.4; was exit 1 before the confirm-gate rebuild on `clicore/confirm`) |

Fleet-canonical table (`clicore/cierrors.ExitCodeFor`), same scheme as `kv`/`stx`/`otx`. **v0.4 Wave 5** added two purely client-side sources of exit 3 that never touch the network: `mbx databases get "1;DROP"` (or any non-numeric positional id on a validated command) and `mbx config add x --url ftp://evil` (or any credential-resolution path — flag/env/config — hitting a non-`https://`/non-local URL).

Every failure also prints one JSON line on stderr — `{"error":{"kind":"…","message":"…"}}`, plus `table`/`column`/`hint`/`db` when known — just before the human `error: …` line. It is not necessarily the first stderr line (warnings and the `database:` echo can precede it), so match the line starting with `{"error":`. Kinds: `validation`, `config_error`, `write_locked`, `unknown_column`, `unknown_table`, `invalid_query`, `query_error`, `unexpected_response`, `auth_missing`, `auth_failed`, `not_found`, `rate_limited`, `server_error`, `timeout`, `network`, `redirect_refused`, `client_error`. `CLAUDE.md` maps each kind to its exit code.

`mbx overview` always prints its JSON snapshot, and exits non-zero when the auth check or the database listing failed; one unreachable database or one failing card is reported in the JSON only.

### Multi-project config

```toml
default_project = "production"

[projects.production]
url = "https://metabase.example.com"
api_key = "mb_..."
write_api_key = "mb_..."   # optional
default_db = 2

[projects.staging]
url = "https://metabase-staging.example.com"
api_key = "mb_..."
default_db = 2
```

A project block can also carry an optional **profile** — what mbx needs to know about that particular Metabase instance. Every part is optional; without it the generic built-ins apply.

```toml
[projects.production]
url = "https://metabase.example.com"
api_key = "mb_..."
default_db = 2
audit_db = 9               # Metabase's application DB exposed as a data source (activity recent)

[projects.production.db_aliases.prod]        # same name as a built-in: replaces its pattern
engine = "mysql"                             # Metabase engine; omit to match any
name = '^example\s+replica$'                 # Go regexp on the database name, case-insensitive; omit to match any

[projects.production.db_aliases.warehouse]   # new name: adds an alias
engine = "clickhouse"

[[projects.production.gotchas]]              # extra schema-gotcha entries
table = "users"
column = "nome"
hint = "the populated column is first_name"
# db = 4                                     # optional; omitted = this project's default_db

[[projects.production.alias_seeds]]          # replaces the built-in seed list of 'aliases sync'
alias = "weekly-orders"
search = "Weekly orders"
```

| Profile field | Used by |
|---|---|
| `audit_db` | `mbx activity recent` (also settable as `MBX_AUDIT_DB`) |
| `db_aliases.<alias>` (`engine`, `name`) | `--database <alias>` — see [Database aliases](#database-aliases) |
| `gotchas` (`table`, `column`, `hint`, optional `db`) | the SQL lint, the `unknown_column` hint, `mbx schema --gotchas` |
| `alias_seeds` (`alias`, `search`) | `mbx aliases sync` |

`mbx config add` on an existing project updates its `url` and `api_key` and keeps everything else — the profile, and `default_db`/`write_api_key` unless you pass `--default-db`/`--write-api-key`. `mbx config add … --dry-run` prints what would be written (keys redacted) and writes nothing.

## gjson `--jq` filters

Not real jq. Examples:

| Expression | Meaning |
|---|---|
| `0.id` | first element's `id` |
| `#.name` | array of every element's `name` |
| `#.{id:id,name:name}` | project per element |
| `#(archived==false)#` | filter array elements |
| `rows.0.0` | first row, first column of a query result (`data.rows.0.0` with `--raw`) |

## Database aliases

`--database` takes a numeric Metabase database id or a named alias. Four aliases are built in — `prod`, `ops`, `clickhouse`, `internal` — and a project can redefine them or add its own under `db_aliases` (see [Multi-project config](#multi-project-config)). Run `mbx databases list` to see the ids, names and engines on your instance.

**Named aliases are resolved LIVE against `GET /api/database`** (matched on engine + a case-insensitive name pattern), never hardcoded to an id — so when a database is retired or re-created under a new id, the alias keeps working. Resolution fails closed, with exit 3: no live database matching is "alias not found" (the message lists the live databases), and **more than one** matching is "ambiguous" — mbx never picks one for you; pass a numeric id or pin the alias in `config.toml`. Every resolved `query`/`schema`/`tables list`/`playground`/`ordini-kpi`/`cards create`/`activity recent` invocation, and `cards execute`, echoes `database: <id> (<name>)` to stderr — numeric ids echo bare (no extra round-trip).

The built-in patterns (`builtinDBAliases` in `internal/commands/dbalias.go`) follow a common naming convention rather than any one instance:

| Alias | Engine | Database name matches |
|---|---|---|
| `prod` | `mysql` | `^production\b.*\breplica$` |
| `ops` | `mysql` | `^operations\b.*\breplica$` |
| `clickhouse` | `clickhouse` | `^clickhouse\s+analytics$` |
| `internal` | `postgres` | `^metabase\s+internal\s+db$` |

If your databases are named differently, define the aliases in the project's profile. For example, given this listing:

| ID | Name | Engine |
|---|---|---|
| 2 | Example Replica | MySQL 8 |
| 7 | Example Analytics | ClickHouse |

`[projects.production.db_aliases.prod]` with `engine = "mysql"`, `name = '^example\s+replica$'` makes `--database prod` resolve to `2`, and a `clickhouse` entry with `engine = "clickhouse"`, `name = '^example\s+analytics$'` resolves to `7`. If database 7 is later dropped, that alias errors out instead of guessing.

## Schema gotchas (default database)

`mbx query` warns on a curated `(db, table, column) -> hint` table (v0.4 Wave 5 — `internal/commands/gotchas.go`, one source of truth shared by the SQL-lint stderr warning, the `unknown_column` error-envelope hint, and `mbx schema --gotchas`); `mbx schema <table>` prints a note when the table has entries. Run `mbx schema --gotchas` for the full list, or `mbx schema --gotchas <table>` to filter — it makes no request and works offline. The lint matches table and column names as whole identifiers, so a query on `ordine_prodotti` does not trigger `prodotti`'s warnings.

The built-in entries below describe the schema mbx was first written against and are bound to the project's default database (2 unless configured). Each was verified live (schema inspection or a live `COUNT(*)`) on the date noted — curated means true, not generated. Add entries for your own schema under `[[projects.<p>.gotchas]]` in `config.toml`; they show up in all three surfaces.

- **`ordini.stato`** — does NOT exist; the actual column is `state` (varchar, English values). Verified 2026-05-08.
- **`ordini.totale_ordine`** — does NOT exist. Revenue isn't directly stored on `ordini`; use `mbx ordini-kpi`'s `gmv` field, or `SUM(op.prezzo * op.quantita)` via `ordine_prodotti` joined on `ordini.id`, windowed on `customer_confirm_at` (placed orders — a `created_at` window over-counts ~2x). The old `JSON_EXTRACT` on `google_analytics_measures` recipe is **dead** (v0.4) — that table has since been dropped.
- **`prodotti.nome`** — exists, but is ~87% NULL. The actually-populated product-name column is `name` (100% filled) — the Italian-named column is the sparse one. Verified 2026-07-20.
- **`prodotti.prezzo_min`** (and `prezzo_max`/`prezzo_web`) — ~97-99% NULL or zero. Not a reliable current-price signal. Verified 2026-07-20.
- **`pharmacy_product_listings.price`** (and `quantity`) — do NOT exist. The table is a lean pharmacy × minsan `fulfillment_type` mapping only (`id`, `pharmacy_code`, `minsan`, `fulfillment_type`, `created_at`, `updated_at`). Verified 2026-07-20.
- **`coupons.status`** — exists, but `status = 1` alone does NOT mean a coupon is live: 99.5% of `status=1` rows have `published=false`. `published` and `visibility` gate usability separately. Verified 2026-07-20.

## Sandbox

When mbx runs under an agent sandbox (e.g. Claude Code's Bash tool), your Metabase host is probably outside the sandbox's default network allowlist, so the Bash invocation needs `dangerouslyDisableSandbox: true` (or the host added to the allowlist).

Forgetting this shows up as a raw connection failure — `kind: "network"` in the error envelope. When mbx runs in agent mode (`CLAUDECODE=1` or `MBX_AGENT_MODE=1`) and the host is not local, the envelope's `hint` names `dangerouslyDisableSandbox` and the host that could not be reached; no host is compiled in. `mbx config doctor` gives the same diagnosis up front (it probes `/api/health` before checking auth), so it is also the fastest way to confirm whether a failure is "forgot the sandbox flag" vs. a real credentials problem.

## License

MIT — see [LICENSE](LICENSE).
