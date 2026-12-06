# CLAUDE.md — mbx

Go CLI for Metabase. Single binary, JSON output, X-API-Key auth. **37 leaf commands across 15 top-level groups** (`mbx --help` is the source of truth for this count; cobra's built-in `completion` and `help` are not counted). Opinionated `--database 2` default (per project: `default_db`; ambient: `MBX_DEFAULT_DB`), dynamic card aliases, HTTP/2 multiplexed transport, one structured JSON error envelope on stderr for every failing command, agent-mode row cap, a write surface (`cards create`, `dashboards create`/`add-card`) gated by `--yes`/`--dry-run` (fleet-shared `clicore/confirm`, refusal exits 6), a curated schema-gotcha table shared by the SQL lint and the error envelope (`schema --gotchas`), hardened input handling (every positional id validated numeric-only before it's spliced into a request; the https-or-localhost URL-scheme guard covers every credential-resolution path, not just `config add`), and credentials resolved as a unit (an API key is never sent to a URL other than the one it was configured with). Instance-specific knowledge — database aliases, the audit database, extra gotchas, alias seeds — comes from an optional per-project profile in `config.toml`; the binary itself carries only generic built-ins. Designed for AI agent integration.

**Dead databases**: since v0.5.0 `mbx overview` reports a database whose `SELECT 1` probe fails as `ok:false` / `database_unreachable` (the probe inspects the in-body failure of Metabase's HTTP-202 response, not just the status code). The `funnel` and `cr-desktop` built-in seed aliases and the `clickhouse` DB alias target ClickHouse databases; if yours are gone, prefer `--database prod`.

**API**: Metabase REST API. Base URL from config (e.g. `https://metabase.example.com`).

## Highlights for agents

| Feature | Behavior |
|---|---|
| Agent mode (`CLAUDECODE=1` or `MBX_AGENT_MODE=1`) | Auto-enables compact JSON, a default `--rows 100` on `mbx query` and `mbx cards execute`, and the sandbox hint on network failures. `CLAUDECODE=1` is set by Claude Code. |
| Structured error envelope | Every failing command — not only `query` — prints exactly one JSON line on stderr, emitted from one place (`Execute()` in `internal/commands/root.go`, built by `internal/commands/envelope.go`) right before the human `error: …` line: `{"error":{"kind":"unknown_column","message":"…","table":"ordini","column":"stato","hint":"…","db":2}}`. `kind` and `message` are always present; `table`/`column`/`hint`/`db` only when known. It is **not necessarily the first stderr line** — the `database:` echo and `warning:`/`note:` lines can precede it — so look for the line starting with `{"error":`, don't `head -1`. Dispatch on `kind` for retry strategy; the full list with exit codes is under [Exit Codes](#exit-codes). `query --csv` and `cards export` failures go through the same envelope, including the case where Metabase's export endpoint responds `200 OK` with a JSON error body instead of real export data. |
| Failed queries inside HTTP 202 | Metabase answers `POST /api/dataset` and `POST /api/card/:id/query` with HTTP 202 even when the query failed; the failure is in the body (`error`, or `status: "failed"`). Every command that runs a query inspects it (`internal/commands/dataset.go`): `query`, `ordini-kpi`, `schema`, `activity recent`, `cards execute`, the database health probes, and `overview --deep` (reported per card as `execute_error`). A SQL mistake (`unknown_column`, `unknown_table`, `invalid_query`) exits 3; anything else (`query_error`, e.g. a dead database) exits 1. A 2xx response that is not a query result at all (an HTML login page, non-result JSON, a truncated body) is `kind: "unexpected_response"`, exit 1 — never an empty result. |
| Sandbox hint | A `network`-kind envelope carries a `hint` naming `dangerouslyDisableSandbox` when mbx runs in agent mode and the failed request's host is not local (`localhost`/`127.0.0.1`/`::1`); the hint names the actual host. No host is hardcoded — a forgotten sandbox flag is the most common cause of a raw connection failure against a host outside the agent sandbox's allowlist. `mbx config doctor` gives the same triage: it probes the unauthenticated `/api/health` endpoint first, so a pure connectivity failure reports `kind: "network"`/exit 1 instead of being misdiagnosed as `auth_failed`. |
| Per-database health (v0.4) | `mbx overview`'s `database_health` array runs a bounded-parallel `SELECT 1` against every listed database and reports `ok`/`kind: "database_unreachable"` per DB — distinguishes "this DB is down" from "no data". `cards execute` does the same probe on failure only (an HTTP error or a failure in the 202 body): if the card's own database is also unreachable, the error gains a `"card's database_id=N unreachable — MySQL KPIs still available via ordini-kpi"` hint. |
| `mbx ordini-kpi --window 24h` | Canonical KPIs without hand-coding SQL. Output: `{order_count, unique_buyers, cancelled, latest, as_of, gmv, window}`. `gmv` (v0.4) is `SUM(op.prezzo * op.quantita)` over PLACED orders (windowed on `customer_confirm_at`, not `created_at` — see [Schema Reality](#schema-reality-verified-2026-05-08-extended-2026-07-20)). Replaces the dead `google_analytics_measures` JSON_EXTRACT recipe (that table has since been dropped). |
| `--database prod\|clickhouse\|ops\|internal\|<project alias>` | Named DB aliases, resolved live against `GET /api/database` on engine + name pattern (never hardcoded ids). Generic built-in patterns, merged with the project's `db_aliases`. Fails closed both ways: no live match is "alias not found", more than one live match is "ambiguous" — never a guess; both are `kind: "validation"`, exit 3, as is an unknown alias name. Every resolved `query`/`schema`/`tables list`/`playground`/`ordini-kpi`/`cards create`/`activity recent` invocation, and a successful `cards execute`, echoes `database: <id> (<name>)` to stderr (bare `database: <id>` when a numeric id or the default was used — no extra round-trip). See [Database aliases](#database-aliases). |
| `truncated: true` JSON marker | Exact: with a row cap N (`--rows N`, or the agent-mode default), mbx requests N+1 rows, returns at most N, and sets `truncated: true` + `row_cap: N` + `row_cap_source: "client"` only when more than N rows existed. A result of exactly N rows is not marked. `row_count` is the number of rows returned. Survives `\| jq`. Same on `cards execute --rows N`. |
| HTTP/2 | `overview` and other multi-call commands multiplex over one TLS connection; a command sends only the requests it needs. `MBX_HTTP1_ONLY=1` falls back to HTTP/1.1. |
| `--timing` | Stderr lines like `mbx: POST /api/dataset — server=3ms wall=607ms`. |
| `--compact` | Force compact JSON output even on TTY (auto in agent mode). |
| Write surface (v0.4) | `mbx cards create` (POST a native-SQL saved question) and `mbx dashboards add-card` (attach a card to a dashboard) join `dashboards create` as gated writes. `add-card` is a mandatory read-modify-write: `PUT /api/dashboard/:id` REPLACES the entire `dashcards` array, so mbx GETs the dashboard immediately before the PUT, hard-asserts a `dashcards` key exists, and passes every existing dashcard through byte-for-byte (raw JSON, never decoded) before appending exactly one new entry — never constructs the array from scratch. The PUT is never retried, and its response is checked for every pre-existing dashcard id. |
| Confirm gate → exit 6 (v0.4) | The gate delegates to the fleet-shared `clicore/confirm` package. `--yes` is the primary confirm flag (`--confirm` is an alias — same underlying var — and `MBX_CONFIRM=1` works too); a refusal is `kind: "write_locked"`, exit **6**. `--dry-run` previews the exact request (method/path/body) without sending it — for `dashboards add-card` this still performs the GET (needed for an accurate preview) but skips the PUT. Local file writes (`config add`, `aliases set`, `aliases sync`) honour `--dry-run` too. |
| Credentials as a unit | `--project P` takes URL, keys and default DB from P and ignores `METABASE_URL`/`METABASE_API_KEY`/`MBX_WRITE_API_KEY`; a key is never sent to a URL other than the one it was configured with (`kind: "config_error"`, exit 3, before any request). `mbx config show` prints where each value came from. See [Authentication](#authentication). |
| `mbx dashboards subscriptions <id>` (v0.4) | Read-only: lists a dashboard's email/Slack subscriptions via `GET /api/pulse?dashboard_id=N` — `GET /api/dashboard/:id/subscriptions` does not exist (a prior research pass fabricated it). |
| `mbx schema --gotchas [table]` (v0.4 Wave 5) | Prints the curated `(db, table, column) -> hint` table — no network call, works offline. The effective table is the built-in entries (`internal/commands/gotchas.go`), bound to the project's default database, plus the project's `[[gotchas]]` entries from `config.toml`. Same source of truth the `mbx query` SQL-lint stderr warning, the `mbx schema <table>` note and the `unknown_column` error-envelope hint read from; a fix to a hint's wording, or a newly curated trap, updates every surface at once. Built-in entries cover `ordini` (`stato`/`totale_ordine`), `prodotti` (`nome`/`prezzo_min`), `pharmacy_product_listings` (`price`/`quantity`), and `coupons` (`status`) — every one verified live on 2026-07-20 (or 2026-05-08 for the original `ordini` pair). |
| `mbx cards metadata <id\|alias>` (v0.4 Wave 5) | One-call "explain this card": `GET /api/card/:id/query_metadata` (fields + database + table metadata together), falling back to a plain `GET /api/card/:id` only when that answers 404 (same shape as `tables get`'s `query_metadata`-then-plain fallback); any other failure is returned as is. Alias-aware via the same `resolveCardID` plumbing as `cards get`/`execute`. No confirm gate (read-only). |
| Input hardening (v0.4 Wave 5, SEC-001/2/3) | Every positional id on a read command that splices it into a URL path or query param (`databases get`, `tables get`, `collections items`, `dashboards get`/`cards`/`related`/`revisions`/`add-card`/`subscriptions`) is validated as a bare non-negative integer BEFORE any request is sent — reject, not sanitize; a path-traversal- or SQL-shaped id (`"1/../2"`, `"1 OR 1=1"`) fails with `kind: "validation"`, exit 3, zero network calls. The `https://`-or-`localhost` URL-scheme guard (`config add`, Wave 2) also runs inside `LoadCredentials` itself, so a hand-edited `config.toml` or a stray `METABASE_URL=http://...` env var fails the same way instead of sailing through unchecked. `schema`'s table-name splice and `activity`'s `--since` interval splice are reject-not-strip allowlist regexes — stripping can silently change a query's meaning; rejecting surfaces the mistake. Usage errors (unknown/malformed flags, wrong positional-argument counts, unknown commands) are `kind: "validation"`, exit 3 as well. |

## Retry and dry-run rules (client layer)

- Retries (`internal/client`): GETs are retried on transport errors, 5xx and 429. Read-only POSTs (`PostQuery`: `/api/dataset`, card query) are retried on transport errors, on 503 (never 500/502/504) and on 429. Writes are never re-sent after they may have been applied: `Post`/`PostWrite` are not retried on 5xx or transport errors (429 only), and `PutWrite` — `dashboards add-card`'s PUT — is never retried at all (not on 5xx, not on a transport error, not on 429). Streamed exports (`PostStream`: `query --csv`, `cards export`) are never retried. `Retry-After` is capped at 60s. A client timeout / context deadline is never retried (a slow `mbx query` is not re-submitted).
- Redirects are followed only to the same scheme + host + port as the original request, and only when the request method is kept; any other redirect is refused (`kind: "redirect_refused"`, exit 1, never retried), so an API key never follows a redirect to another host or from https to http, and a POST/PUT that a redirect would turn into a GET is not reported as if it had been carried out.
- A 2xx `text/html` response on the export endpoints (`query --csv`, `cards export`) — a login or proxy page answering in Metabase's place — is an error (`kind: "unexpected_response"`, exit 1), not export data.
- `--dry-run` is also enforced in the client: any non-read-only request returns `client.ErrDryRun` after printing method/path/body, and `Execute()` maps that to exit 0. Use `PostQuery` for read-only POSTs. `TestDryRun_WholeTreeSendsNoWrites` walks the whole command tree.

## Authentication

Credentials are resolved as a unit (`config.LoadCredentials`), so that an API key is only ever sent to the URL it was configured alongside.

**Without `--project`** — first non-empty wins, per field:

| Field | Order |
|---|---|
| URL | `--url` > `METABASE_URL` > default project's `url` |
| API key | `--api-key` > `METABASE_API_KEY` > default project's `api_key` |
| Write key | `MBX_WRITE_API_KEY` > default project's `write_api_key` (there is no flag) |

The default project is `default_project` in `~/.config/mbx/config.toml` (`$XDG_CONFIG_HOME/mbx/config.toml` when that variable is set).

**With `--project P`** — P is the unit: URL, API key, write key and default DB come from P's block. `METABASE_URL`, `METABASE_API_KEY` and `MBX_WRITE_API_KEY` are ignored; when one of them differs from what P supplies, stderr gets `note: --project P overrides <vars> from the environment`. `--url`/`--api-key` still override individually. `--project` with no config file, an unknown project, or a block missing `url`/`api_key` is an error (`kind: "config_error"`, exit 3) — it never falls back to the environment.

**Pairing check** (before any request): each key is checked against the URL its own source defines — a project's key against that project's `url`, `METABASE_API_KEY`/`MBX_WRITE_API_KEY` against `METABASE_URL` when that is set. If the URL actually chosen is a different one (project key + a different `METABASE_URL` or `--url`; env key paired with `METABASE_URL` + a different `--url`), resolution fails with `kind: "config_error"`, exit 3, instead of sending the key elsewhere. A key passed with `--api-key` is explicit and never checked. A key-only source (e.g. `METABASE_API_KEY` without `METABASE_URL`) may be used with a URL from elsewhere. URLs are compared after normalising scheme, host case, default port and trailing slash. When URL and read key resolve coherently but the write key belongs to another URL, the write key is dropped with a `note:` (writes then use the read key) instead of failing the command.

**Other configuration errors** (all `kind: "config_error"`, exit 3): a malformed or unreadable `config.toml` (the message names the file; this is an error even when flags or env could supply complete credentials — it used to surface as missing credentials, exit 2), an invalid profile field, a `default_project` that names no block, and an invalid `MBX_DEFAULT_DB`/`MBX_AUDIT_DB`. A missing config file is not an error. No URL or no API key from any source is `kind: "auth_missing"`, exit 2. A non-`https://` URL for a non-local host is `kind: "validation"`, exit 3.

**Default database**: with `--project`: project `default_db` > `MBX_DEFAULT_DB` > 2. Without: `MBX_DEFAULT_DB` > default project's `default_db` > 2. `MBX_DEFAULT_DB` and `MBX_AUDIT_DB` are parsed strictly — anything but a positive integer (`2abc`, `0`, `-1`) is an error, not silently ignored.

**Default project shadowing**: without `--project`, the default project's `default_db` and profile apply only when the resolved URL equals that project's `url` — if `--url`/`METABASE_URL` points at another host, they describe a different Metabase and are left out.

For write commands (`dashboards create`/`add-card`, `cards create`) the write key is used when one resolved; otherwise the read key.

### Multi-project config

```toml
default_project = "production"

[projects.production]
url = "https://metabase.example.com"
api_key = "mb_..."
write_api_key = "mb_..."   # optional, separate key for writes
default_db = 2

# Optional instance profile — every part is optional:
audit_db = 9               # Metabase's application DB exposed as a data source (activity recent)

[projects.production.db_aliases.prod]        # same name as a built-in: replaces its pattern
engine = "mysql"                             # Metabase engine; omit to match any
name = '^example\s+replica$'                 # Go regexp on the database name, case-insensitive; omit to match any

[projects.production.db_aliases.warehouse]   # new name: adds an alias
engine = "clickhouse"

[[projects.production.gotchas]]              # extra lint / hint entries
table = "users"
column = "nome"
hint = "the populated column is first_name"
# db = 4                                     # optional; omitted = this project's default_db

[[projects.production.alias_seeds]]          # replaces the built-in seed list of 'aliases sync'
alias = "weekly-orders"
search = "Weekly orders"
```

| Profile field | Shape | Used by |
|---|---|---|
| `audit_db` | positive database id | `activity recent` |
| `[projects.<p>.db_aliases.<alias>]` | `engine` and/or `name` (regexp) — at least one | `--database <alias>` |
| `[[projects.<p>.gotchas]]` | `table`, `column`, `hint` required; optional `db` | SQL lint, `unknown_column` hint, `schema --gotchas` |
| `[[projects.<p>.alias_seeds]]` | `alias`, `search` required | `aliases sync` |

The file is validated on load: a `db_aliases` entry with neither `engine` nor `name`, a `name` that is not a valid regexp, or a gotcha/seed with a missing field is a `config_error`.

## Global Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--url` | — | METABASE_URL override |
| `--api-key` | — | METABASE_API_KEY override |
| `--project` | — | Named project from config, resolved as a unit (env credentials ignored) |
| `--database` | project default (2) | `prod`\|`clickhouse`\|`ops`\|`internal`\|`<alias from the project's db_aliases>`\|`<numeric id>` for `query`/`schema`/`tables list`/`playground`/`ordini-kpi`/`cards create`/`activity recent`. Named aliases resolve live against `GET /api/database`. |
| `--json` | false | Force JSON output even on TTY |
| `--jq` | — | gjson path filter (NOT real jq) |
| `--yes` | false | Required for write commands (`--confirm` is an alias — same var — `MBX_CONFIRM=1` also works) |
| `--dry-run` | false | Preview a write (API request or local file write) without performing it |
| `--timeout` | 60s | HTTP timeout; an invalid duration is a validation error (exit 3) |
| `--compact` | false | Force compact JSON output (auto in agent mode) |
| `--timing` | false | Log per-call wall + server time to stderr |
| `--verbose`, `-v` | false | Log HTTP requests to stderr |

## Commands

### config

```bash
mbx config doctor              # verify auth, report key permissions group
mbx config doctor --json       # one JSON object on stdout, no stderr preamble (v0.4)
mbx config doctor --require    # non-OK result -> typed error, non-zero exit (auth issues exit 2) (v0.4)
mbx config show                # resolved creds (keys redacted) + where each came from
mbx config path                # print resolved config file path
mbx config add <name> --url <url> --api-key <key> [--write-api-key <key>] [--default-db <id>]  # (v0.4)
mbx config add <name> --url <url> --api-key <key> --dry-run   # preview, writes nothing
```

`config doctor` always prints one JSON object to stdout summarizing the result (`ok`, and on failure `kind`/`message`/`remediation` — e.g. `kind: "auth_missing"` for missing credentials, `kind: "config_error"` for a malformed config file, an unknown `--project`, or a key that would be sent to a URL it was not configured for). `--json` additionally suppresses the human-readable stderr preamble. `--require` promotes the permission-group probe (normally advisory) to a hard failure too, so scripts can gate purely on exit code.

`config doctor` probes the **unauthenticated** `/api/health` endpoint *before* the auth check (v0.4) — a connectivity failure (sandbox block, DNS miss, timeout) there reports `kind: "network"`/`"timeout"` (exit 1) instead of falling through to the `/api/user/current` check and being misdiagnosed as `auth_failed`; the credentials were never the problem. In agent mode, a `network`-kind probe failure against a non-local host puts the sandbox hint in `remediation`. The same triage applies to the `--require`-gated permission-group probe: a network-class failure there reports its real `kind`/exit 1, not a fabricated `not_authorized`/exit 2.

`config show` prints one JSON object (no request is made; `--jq` is not applied): `url`, `url_source`, `api_key` (redacted), `api_key_source`, `write_api_key` (redacted), `write_api_key_source` (only when a separate write key is in use), `has_write_key`, `default_db`, `project` (the selected config project — `--project`, else `default_project`; `""` when none), `config_path`, `warnings` (only when there are any — the same text other commands print as `note:` lines on stderr) and `profile` (only when a profile field is set: `audit_db`, the `db_aliases` names, and the number of `gotchas` and `alias_seeds`). Sources are `flag`, `env` or `project:<name>`.

`config add` writes an atomic `[projects.<name>]` block; the first project added becomes `default_project`. `--url` must be `https://`, or `http://` for `localhost`/`127.0.0.1` only (SEC-001, landed early — Wave 2). `--url` and `--api-key` are required (`kind: "validation"`, exit 3 without them). Re-adding an existing project replaces `url` and `api_key`; it keeps the profile fields (`audit_db`, `db_aliases`, `gotchas`, `alias_seeds`), and keeps `default_db` and `write_api_key` unless `--default-db` / `--write-api-key` are passed. `--dry-run` prints what would be written (JSON on stdout, keys redacted, `action: "add"|"replace"`) and leaves the file untouched. **v0.4 Wave 5** moved the canonical scheme-check implementation into `internal/config` (`ValidateURLScheme`, `config add`'s check is a thin wrapper around it) and wired it into `LoadCredentials` itself — so the guard covers every credential-resolution path (`--url` flag, `METABASE_URL` env, a hand-edited `config.toml` project block), not just the one command that writes a new entry. A violation there returns a typed `*config.InvalidURLSchemeError` (`kind: "validation"`, exit 3).

**API**: `GET /api/health` (unauthenticated connectivity probe, v0.4), `GET /api/user/current` (auth check), `GET /api/permissions/group` (probe write capability).

### query

```bash
mbx query "<SQL>"                                   # project default database (2 unless configured)
mbx query "<SQL>" --database prod                   # live-resolved alias; prefer it, ids churn
mbx query "<SQL>" --database 34                     # by numeric id
mbx query "<SQL>" --rows 500                        # client row cap (0 = unlimited; agent mode defaults to 100)
mbx query "<SQL>" --csv > out.csv                   # CSV output (RFC 4180), uncapped export endpoint
mbx query "<SQL>" --raw                             # raw Metabase response (with .data.cols)
mbx query "<SQL>" --no-lint                         # suppress schema-gotcha warnings (see 'mbx schema --gotchas')
```

Default response shape (simplified):

```json
{
  "columns": ["orders"],
  "rows": [[1234]],
  "row_count": 1,
  "running_ms": 23,
  "database_id": 2
}
```

**Row caps**: with a cap N (`--rows N`, or 100 in agent mode when `--rows` isn't given) mbx asks Metabase for N+1 rows, returns at most N, and adds `truncated: true`, `row_cap: N`, `row_cap_source: "client"` only when more than N rows existed — exactly N rows is not marked. `row_count` is the number of rows returned. `--raw` requests exactly N and prints Metabase's response untouched (no marker). With no client cap, a result of exactly 2,000 rows is marked `truncated: true`, `row_cap: 2000`, `row_cap_source: "server"` — Metabase's own display cap, a heuristic ("may be truncated"). `--csv` goes through the export endpoint and is uncapped (`--rows` is ignored, with a stderr note).

**Failures**: a query that fails inside the 202 body is an error: `unknown_column` (with `table`, `column` and the curated `hint` when one exists), `unknown_table`, `invalid_query` — exit 3 — or `query_error` (e.g. the database connection cannot be opened) — exit 1. `--csv` failures are classified the same way.

**API**: `POST /api/dataset` with `{"database": <id>, "type": "native", "native": {"query": "..."}}` (plus `constraints.max-results`/`max-results-bare-rows` when a row cap applies); `POST /api/dataset/csv` for `--csv`.

**Lint**: fires stderr warnings from the effective gotcha table (see [`mbx schema --gotchas`](#schema)) whenever a query's database and SQL match a `(db, table)` pair and reference the flagged column. Both table and column are matched as whole identifiers, not substrings — `u.cognome` does NOT fire the `prodotti.nome` warning, and a query on `ordine_prodotti` does NOT fire `prodotti`'s warnings. Built-in entries cover `ordini`, `prodotti`, `pharmacy_product_listings`, `coupons`; the project's `[[gotchas]]` add more. Suppress with `--no-lint`.

### schema

```bash
mbx schema ordini              # INFORMATION_SCHEMA columns; stderr note when the table has curated gotchas
mbx schema users --database 4  # against another MySQL/Postgres database
mbx schema --gotchas           # effective (db, table, column) -> hint table, no network call
mbx schema --gotchas coupons   # filtered to one table
```

**API**: same as `query` — runs `SELECT … FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_NAME = '<arg>'` against the resolved database and prints the simplified query shape. When the gotcha table has entries for that `(db, table)`, a stderr `note:` names the flagged columns and points at `mbx schema --gotchas <table>`. A query that fails inside the 202 body is an error (it used to print an empty result and exit 0).

No database id is special-cased. On a database without a usable `INFORMATION_SCHEMA` (ClickHouse, for one) the query simply fails, and when the target's engine is ClickHouse the error carries a hint to use `mbx tables list --database <id>` / `mbx tables get <id>` instead. The engine is known for free when `--database` was a named alias; for a numeric id it costs one best-effort `GET /api/database`, on the failure path only.

`--gotchas` makes no request and works offline (and before any credentials exist): it renders the built-in entries from `internal/commands/gotchas.go`, bound to the project's default database, plus the project's `[[gotchas]]` entries (a configured entry with the same db/table/column replaces a built-in). If the project profile cannot be loaded, it falls back to the built-ins on DB 2 with a stderr note.

Table-name arg is validated against an identifier allowlist (`^[A-Za-z_][A-Za-z0-9_]*$`, v0.4 Wave 5) before being spliced into the `INFORMATION_SCHEMA` query — an invalid name is rejected (`kind: "validation"`, exit 3), not silently stripped down to something else.

### databases

```bash
mbx databases list
mbx databases get 2
```

**API**: `GET /api/database`, `GET /api/database/:id`. Response is unwrapped from `{data: [...]}` envelope. `get`'s `<id>` is validated as a bare non-negative integer before being spliced into the path (v0.4 Wave 5, `kind: "validation"`/exit 3 on rejection, zero network calls) — e.g. `mbx databases get "1;DROP"` fails closed instead of sending a malformed request.

### tables

```bash
mbx tables list                       # filtered to default DB by default
mbx tables list --database ops        # by named alias
mbx tables list --database 0          # all DBs
mbx tables get 12345                  # full schema (columns, types) for table id
```

**API**: `GET /api/table` (bare array), `GET /api/table/:id/query_metadata` (preferred) with fallback to `GET /api/table/:id` only when that answers 404 — an auth or network failure is returned as is. `get`'s `<id>` is validated numeric-only before either path is spliced (v0.4 Wave 5, same as `databases get`).

### cards

```bash
mbx cards list                                                  # all saved questions
mbx cards get 53                                                # by numeric ID
mbx cards get orders-by-product                                 # by alias
mbx cards execute orders-by-product                             # run the saved question
mbx cards execute orders-by-product --rows 500                  # client row cap (0 = unlimited)
mbx cards execute funnel --param from_date=2026-05-01 \
                        --param to_date=2026-05-08              # parameterized (v0.2)
mbx cards export 53 --format csv --param from_date=2026-05-01   # parameterized export
mbx cards export 53 --format csv                                # csv | json | xlsx
mbx cards dashboards 53                                         # dashboards using this card
mbx cards revisions orders-by-product                           # revision history (v0.2)
mbx cards create --name "orders" --sql "SELECT 1" --database prod --yes         # write — gated (v0.4)
mbx cards create --name "orders" --sql "SELECT 1" --database prod --alias o     # + register a local alias
mbx cards create --name "orders" --sql "SELECT 1" --database prod --dry-run    # preview only
mbx cards metadata 53                                           # query_metadata, fallback to plain card on 404
mbx cards metadata orders-by-product                            # by alias
```

Aliases live in `~/.config/mbx/aliases.toml` and resolve to `card_id` + `database_id`. Run `mbx aliases sync` to refresh. An alias that is not in the file is `kind: "validation"`, exit 3, before any request. An unknown subcommand under a group (`mbx cards bogus`) is a validation error too, not a help page with exit 0.

`execute` prints the same simplified shape as `query`. `--rows N` caps the result client-side (0 = unlimited; agent mode defaults to 100 when `--rows` isn't given) with the same `truncated`/`row_cap`/`row_cap_source: "client"` markers, set only when more than N rows existed. With no cap in effect (or a cap of 2,000 or more) a result of exactly 2,000 rows gets the heuristic `row_cap_source: "server"` marker, as on `query`. After a successful run it echoes the card's authoritative `database_id` to stderr the same way `--database` resolution does (v0.4) — `database: 2 (Example Replica)` — since a card silently pointed at the wrong DB was otherwise indistinguishable from "no data".

On execution failure — an HTTP error, or a failure inside the 202 body, which is how a dead database actually presents — `execute` probes the card's own database with a cheap `SELECT 1` (v0.4): if that also fails, the error gains a `"card's database_id=N unreachable — MySQL KPIs still available via ordini-kpi"` hint, so a dead database (one that has been down for days, say) doesn't read as "the card/SQL is broken". Probe only runs on the failure path — no extra round-trip when the query succeeds.

`--param slug=value` is repeatable. Slugs come from the card's `parameters[].slug`; `mbx cards get <id> --jq 'parameters'` to inspect. Unknown slug → validation error listing all available slugs. `export --format` accepts `csv`, `json`, `xlsx`; anything else is a validation error.

`mbx cards create` (v0.4, W10a) POSTs a new native-SQL saved question. `--database` resolves through the same alias plumbing as `query`/`schema` (it's the persistent root flag) and echoes the resolved DB to stderr. Requires `--yes` (or `--confirm`/`MBX_CONFIRM=1`); `--dry-run` prints the would-be `POST /api/card` body without sending it. The request body is exactly `{name, display, visualization_settings: {}, dataset_query: {database, type: "native", native: {query}}}` plus optional `collection_id`/`description` — verified against the Metabase `v0.53.6.1` source (`api/card.clj`) and re-checked live on `v0.58.22`. With `--alias`, registers the new card in `~/.config/mbx/aliases.toml` (same `Set`/`Save` plumbing as `aliases sync`); an alias with no letter or digit in it is rejected before the card is created.

**Partial-success handling**: the card POST and the alias save are two separate steps — if the card is created but the alias save then fails (disk full, bad `XDG_CONFIG_HOME`, etc.), the card already exists in Metabase. The command still prints the created card's `id`/`name`/`database_id` to stdout via the normal output path (so an agent loop isn't left with no id to reference), then returns an error that explicitly says **do not retry create** (retrying would create a second card) and names the recovery command: `mbx aliases set <alias> --card-id <id> --database-id <id>` (see [aliases](#aliases)).

`mbx cards metadata <id|alias>` (v0.4 Wave 5, W13) is a one-call "explain this card" shortcut: `GET /api/card/:id/query_metadata` returns field/database/table metadata together — up to three separate calls otherwise — falling back to plain `GET /api/card/:id` only if that answers 404 (`query_metadata` was added in Metabase v0.51; the fallback keeps this working against an older instance too, same "richer endpoint, fall back" shape as `tables get`). Any other failure (auth, network, 5xx) is returned as is. Read-only, no confirm gate.

**API**: `GET /api/card`, `GET /api/card/:id`, `GET /api/card/:id/query_metadata` (v0.4 Wave 5, `metadata`), `POST /api/card/:id/query`, `POST /api/card/:id/query/:format`, `GET /api/card/:id/dashboards`, `GET /api/revision?entity=card&id=:id`, `POST /api/card` (v0.4, write).

### dashboards

```bash
mbx dashboards list
mbx dashboards get 100
mbx dashboards cards 100              # cards on a dashboard
mbx dashboards related 100            # related dashboards
mbx dashboards revisions 100          # revision history
mbx dashboards create --name "Foo" --description "Bar" --yes         # write — gated
mbx dashboards add-card 100 53 --yes                                 # attach card 53 (v0.4, write — gated)
mbx dashboards add-card 100 orders-by-product --row 4 --yes          # explicit row, card by alias
mbx dashboards add-card 100 53 --dry-run                             # preview only (still GETs, no PUT)
mbx dashboards subscriptions 100                                     # email/Slack subscriptions (v0.4, read-only)
```

`mbx dashboards create`/`add-card` are gated writes. Refuse without `--yes` (or `--confirm`/`MBX_CONFIRM=1`) — exit **6** (`write_locked`). They use the write key when one resolved (see [Authentication](#authentication)), otherwise the read key. `--dry-run` previews the request without sending it. `create` without `--name` is a validation error (exit 3).

`get`/`cards`/`related`/`revisions`/`add-card` (its `<dashboard>` arg)/`subscriptions` all validate their id/`<dashboard>` argument as a bare non-negative integer before splicing it into a path or query param (v0.4 Wave 5, `kind: "validation"`/exit 3, zero network calls on rejection) — `<card>` on `add-card` is exempt from this specific check since it legitimately accepts a non-numeric local alias (resolved through the existing `resolveCardID` plumbing, which only ever produces a validated int; an unknown alias is a validation error).

`mbx dashboards add-card <dashboard> <card>` (v0.4, W10b) attaches an existing card to a dashboard. `<card>` accepts a numeric id or a local alias. **This is the dangerous write in the fleet**: `PUT /api/dashboard/:id` has full-replacement semantics for the `dashcards` array — a PUT body that omits an existing dashcard *deletes* it. mbx therefore does a mandatory read-modify-write: one `GET /api/dashboard/:id` immediately before the PUT (there is no second read), a hard assert that the response has a `dashcards` array (a failed GET, or invalid or truncated JSON from it, aborts with no PUT), every existing dashcard passed through as raw JSON (never decoded into a typed struct — this is what preserves fields like `parameter_mappings`/`series`/`action_id` byte-for-byte), exactly one new dashcard appended (`{id: -1, card_id, row, col, size_x, size_y, parameter_mappings: [], series: []}`), and the whole thing PUT back. If the dashboard has tabs, the new card targets the first tab unless `--tab <id>` names another (a `--tab` that doesn't match — the error lists the valid tab ids — or a `--tab` given for a dashboard without tabs is a validation error, exit 3, with no PUT). Without `--row`, auto-placement is **per tab**: the new card goes below every existing card on its target tab (`row = max(existing row + size_y)` over that tab's cards, 0 for an empty tab; over all cards when the dashboard has no tabs). A safety-belt assertion (`len(new dashcards) == len(existing)+1`) runs immediately before the PUT. `<dashboard>` is validated numeric-only first (v0.4 Wave 5), then a plain refusal (no `--yes`, no `--dry-run`) is checked **before** the GET, so an invalid-id or unconfirmed invocation makes zero network calls; `--dry-run` still needs the GET for an accurate preview.

The PUT is sent once — the client never retries it. After the PUT, mbx checks that every dashcard id that was on the dashboard before the write is still present in the response, and fails loudly if one is missing, pointing at `mbx dashboards revisions <id>` to recover — do not re-run `add-card` in that case. A 2xx PUT response that is not valid JSON (a login or proxy page answering in Metabase's place) is an error too (`kind: "unexpected_response"`, exit 1): the write may not have been applied, so check `mbx dashboards cards <id>` before re-running. When the PUT itself fails, the error (and the envelope's `hint`) says whether the write may have been applied: after a 5xx, a transport error or a refused redirect it may or may not have been — check the dashboard (`mbx dashboards cards <id>`) before re-running, or the card may end up attached twice; after a 429 or another 4xx it was not applied and `add-card` can be re-run.

**Not atomic — this is a time-of-check/time-of-use gap, not something id validation touches.** The read-modify-write has no locking: a concurrent `add-card` run, or a human editing the dashboard in the Metabase UI, between this command's GET and PUT gets silently overwritten by the PUT (last write wins). Reading immediately before the PUT keeps that window short and the post-write check detects a lost card; neither makes the write atomic. Don't run concurrent `add-card`s against the same dashboard.

`mbx dashboards subscriptions <id>` (v0.4, W12) is read-only: `GET /api/pulse?dashboard_id=N` — **not** `GET /api/dashboard/:id/subscriptions`, which does not exist (a prior research pass fabricated it). Renders per-subscription name plus per-channel `channel_type`/schedule (`schedule_type`/`hour`/`day`/`frame` — these fields live on the channel, not the pulse root)/recipients (email channels) or `slack_channel` (Slack). Empty list → `[]`, exit 0. The pulse namespace is deprecated upstream (Metabase v0.54 moved alerts to `/api/notification`); `subscriptions` was verified working on `v0.58.22` (2026-11-12) — re-test before the next Metabase upgrade and plan the move to `/api/notification`.

**API**: `GET /api/dashboard`, `GET /api/dashboard/:id`, `GET /api/dashboard/:id/related`, `GET /api/dashboard/:id/revisions`, `POST /api/dashboard`, `PUT /api/dashboard/:id` (v0.4, write — `add-card`'s read-modify-write target; stable through v0.62.5, unlike the deprecated `PUT /:id/cards`), `GET /api/pulse?dashboard_id=N` (v0.4, `subscriptions`).

### collections

```bash
mbx collections list
mbx collections items 3               # items in collection 3
```

**API**: `GET /api/collection`, `GET /api/collection/:id/items`. `items`'s `<id>` is validated numeric-only before being spliced into the path (v0.4 Wave 5, same as `databases get`).

### search

```bash
mbx search "ordini"                                       # all models
mbx search "Funnel" --models card                         # cards only
mbx search "Funnel" --models card,dashboard --limit 10
```

**API**: `GET /api/search?q=<q>&models=<csv>&limit=<N>`.

### users

```bash
mbx users list
```

**API**: `GET /api/user`. Read-only by design — no create/edit/delete in v0.

### aliases

```bash
mbx aliases list                  # current aliases (alphabetical by alias name)
mbx aliases sync                  # refresh from /api/search → ~/.config/mbx/aliases.toml
mbx aliases sync --dry-run        # run the searches, print what would change, write nothing
mbx aliases set <alias> --card-id <id> [--database-id <id>] [--name <name>]   # manual register (v0.4)
mbx aliases set <alias> --card-id <id> --dry-run                              # print the mapping, write nothing
```

`aliases set` (v0.4) writes `alias -> card_id` directly, no network call, bypassing `sync`'s search-based resolution. Its main use is recovering from `cards create --alias` succeeding at the card POST but failing to save the alias — see [cards](#cards). `--card-id` must be a positive integer and the alias needs at least one letter or digit (validation error otherwise).

`aliases sync` walks a seed list and resolves each seed to the current best-match card. The seed list is the project's `[[alias_seeds]]` entries (`alias` + `search`, see [Multi-project config](#multi-project-config)) when the project has any — they replace the built-in list wholesale — otherwise the built-in seeds:

| Alias | Search query |
|---|---|
| `orders-by-product` | "Order Distributions per ProductType" |
| `minsan-by-product` | "Minsan Distributions per ProductType" |
| `funnel` | "Website Funnel Trend" (ClickHouse-backed) |
| `cr-desktop` | "CR Desktop" (ClickHouse-backed) |

Seeds are search queries, not card ids. A seed with no match is skipped with a stderr warning (exit stays 0); existing aliases not in the seed list are preserved. An auth, network or server error during the sync fails the command (non-zero exit) and nothing is written — a failed lookup is not treated as "no match". `--dry-run` still runs the read-only searches and prints what each alias would resolve to, but leaves `aliases.toml` untouched.

`gmv-by-product` was removed from the built-in seed list (v0.4): the card queries the dropped `google_analytics_measures` table and hard-fails live. Use `mbx ordini-kpi`'s `gmv` field instead. A pre-existing local `aliases.toml` may still carry a stale `gmv-by-product` entry from an earlier sync — `mbx aliases sync` no longer re-seeds it but doesn't remove it either; hand-edit the file to drop it.

If a card is renamed/archived in Metabase, `mbx aliases sync` will re-resolve to the new best match (or skip with a stderr warning if no match).

Alias keys are slugified (lowercase, hyphenated). Edit `~/.config/mbx/aliases.toml` directly to add custom aliases.

**API**: `GET /api/search?q=<seed-query>&models=card`, then `GET /api/card/:id` for authoritative `database_id`.

### playground

```bash
mbx playground "SELECT 1"                          # project default database
mbx playground "SELECT 1" --database ops           # by named alias
```

Prints `<base>/question#<hash>`, where the hash is the URL-safe base64 (padding kept) of the ad-hoc card JSON (`{"dataset_query":{"type":"native","native":{"query":…,"template-tags":{}},"database":<id>},"display":"table","visualization_settings":{}}`) — the form Metabase's frontend decodes from the URL hash. Pipe to `xdg-open`/`open`/`pbcopy` to use. No request is made unless `--database` is a named alias.

### activity (v0.2)

```bash
mbx activity recent                                    # last 25 query executions
mbx activity recent --since "24 hours" --limit 100
mbx activity recent --database 9                       # name the audit database explicitly
mbx activity recent --jq 'rows.#.{when:0,ms:1,rows:2,user:10,card:9}'
```

The Metabase REST `/api/activity` endpoint was removed in newer versions. mbx instead reads query-execution history from Metabase's own application database (Postgres), which only works if your instance exposes that database as a Metabase data source. Which database that is — first match wins:

1. `--database <id|alias>`
2. `audit_db` in the project block of `config.toml`, or `MBX_AUDIT_DB` (with `--project` the project's `audit_db` wins over the variable; without, the variable wins)
3. the live `internal` alias (built-in pattern: a Postgres database named "Metabase Internal DB", unless the project's `db_aliases` redefine it)

When none resolves, the command fails with a validation error (exit 3) that says how to set it. The resolved database is echoed to stderr (`database: <id> (<name>)`).

Output is the simplified query shape (`columns`, `rows`, …), with columns in this order: `started_at`, `running_time` (ms), `result_rows`, `context`, `error`, `cache_hit`, `card_id`, `dashboard_id`, `database_id`, `card_name`, `executor_email`, `database_name` — so `--jq` filters start at `rows.#`. A query that fails inside the 202 body is an error (it used to print an empty result and exit 0).

**API**: `POST /api/dataset` against the resolved audit database with native SQL (Postgres).

TTY table columns: `WHEN`/`MS`/`ROWS`/`CONTEXT`/`ERROR`/`CARD`/`USER`/`DB` (v0.4 — before this the TTY table hard-failed with `no array at "@this"` on every invocation, since the column map expected the old, long-removed `/api/activity` REST shape; any future column-map drift on any command now degrades soft to JSON with a stderr note instead of failing the command).

`--since` is validated against an allowlist regex (`^[0-9a-zA-Z ]+$`, v0.4 Wave 5) before being spliced into the Postgres `INTERVAL` literal — an invalid value is rejected (`kind: "validation"`, exit 3), not silently stripped down to something else.

### overview

```bash
mbx overview                  # parallel: DB list + per-DB health + named cards + auth (<2 s)
mbx overview --deep            # also round-trip-execute every named card (5-30 s)
```

Output keys: `url`, `default_db`, `databases`, `database_health`, `user`, `named_cards` (when `aliases.toml` has entries), `elapsed_ms`, and `errors` (when any call failed).

`database_health` (v0.4) is a bounded-parallel (4 at a time) `SELECT 1` liveness probe against every database `GET /api/database` lists — each entry carries `id`/`name`/`engine`/`ok`, plus `kind: "database_unreachable"` and `error` on failure. Distinguishes "this DB is down" from "no data" (without it, a database that stays down for days looks the same as an empty result). A probe whose 2xx response is not a query result (a login or proxy page, say) counts as failed with `kind: "unexpected_response"` instead — the body says nothing about the database itself.

**Exit code**: `overview` always prints its JSON, but exits non-zero when the auth check or the database listing failed (2 for a 401/403, 1 for a network failure, …) — the snapshot itself is not usable then. A single failing card or one unreachable database is reported in the JSON only (exit 0). With `--deep`, a card whose execution fails — including a failure inside the 202 body — gets `execute_error` instead of `execute_row_count`/`execute_running_ms`.

**API**: parallel goroutines:
- `GET /api/database`, then a bounded-parallel `POST /api/dataset` (`SELECT 1`, ~3s timeout) per database (v0.4)
- `GET /api/user/current`
- For each alias in `aliases.toml`: `GET /api/card/:id` (cheap metadata — last_query_start, average_query_time, archived, database_id)
- With `--deep`: also `POST /api/card/:id/query`

## Database aliases

`--database` takes a numeric id or a named alias. Named aliases are resolved live against `GET /api/database` (fetched once per invocation) by engine + a case-insensitive name pattern — never a hardcoded id. Built-in patterns (`builtinDBAliases` in `internal/commands/dbalias.go`) are generic:

| Alias | Engine | Name pattern |
|---|---|---|
| `prod` | `mysql` | `^production\b.*\breplica$` |
| `clickhouse` | `clickhouse` | `^clickhouse\s+analytics$` |
| `ops` | `mysql` | `^operations\b.*\breplica$` |
| `internal` | `postgres` | `^metabase\s+internal\s+db$` |

The project's `[projects.<p>.db_aliases.<alias>]` entries are merged on top: the same name replaces a built-in, a new name adds an alias (names are case-insensitive; an empty `engine` or `name` matches anything, but at least one must be set). Resolution fails closed: an unknown alias name (rejected before any request), no live match, and more than one live match are all `kind: "validation"`, exit 3 — the message lists the live databases and the `config.toml` section to pin the alias in. Numeric ids, the unset default and `0` resolve without a request and echo bare (`database: 2`).

## Output Conventions

- **TTY**: table when a column layout is registered for the command (databases, tables, cards, dashboards, collections, users, search, aliases, `schema.gotchas` (v0.4 Wave 5), `activity.recent`). Otherwise JSON.
- **Pipe / `--json`**: JSON.
- **`--jq <expr>`**: applied on the JSON path; gjson syntax (NOT real jq).
- **stderr**: `database:` echo, `warning:`/`note:` lines, then on failure the `{"error":…}` envelope line followed by the human `error: …` line.

## Exit Codes

| Code | Meaning |
|---|---|
| 0 | success (including `--dry-run`) |
| 1 | API or runtime error (network, timeout, 5xx, a query that failed for a non-SQL reason such as a dead database, an unexpected or undecodable response, a refused redirect) |
| 2 | auth error (401/403, or missing credentials — `kind: "auth_missing"`, v0.4) |
| 3 | validation — a Metabase 400; a SQL mistake reported by a query (`unknown_column`, `unknown_table`, `invalid_query`); a configuration error (`config_error`); or a client-side rejection before any request is sent: a malformed positional id, a non-`https://`/non-local URL, a usage error (missing/invalid flag, flag-parse error, wrong positional-argument count, unknown command or subcommand, invalid `--timeout`), an invalid `--window`/`--since`/table name/`--format`/`--param`, an unknown, not-found or ambiguous `--database` alias, an unknown card alias |
| 4 | not found (404) |
| 5 | rate limited (429) |
| 6 | write refused — `--yes`/`--confirm`/`MBX_CONFIRM=1` not given (`kind: "write_locked"`, v0.4) |

Envelope `kind` → exit code:

| `kind` | Exit | Source |
|---|---|---|
| `validation` | 3 | client-side rejection (`*commands.validationError`, `*config.InvalidURLSchemeError`) |
| `config_error` | 3 | `*config.ConfigError` — config file, project selection, key/URL pairing, `MBX_DEFAULT_DB`/`MBX_AUDIT_DB` |
| `unknown_column`, `unknown_table`, `invalid_query` | 3 | query failed inside a 2xx body (or an HTTP 400 naming an unknown column/table) |
| `query_error` | 1 | query failed inside a 2xx body for another reason (e.g. the database connection cannot be opened) |
| `unexpected_response` | 1 | a 2xx response that is not a query result / not export data |
| `auth_missing` | 2 | no URL or API key resolved |
| `auth_failed` | 2 | HTTP 401/403 |
| `not_found` | 4 | HTTP 404 |
| `rate_limited` | 5 | HTTP 429 |
| `server_error` | 1 | HTTP 5xx |
| `timeout`, `network` | 1 | transport-layer failure (client timeout; dial error, DNS miss, TLS handshake failure, dropped connection) |
| `redirect_refused` | 1 | redirect to another scheme/host/port |
| `write_locked` | 6 | confirm gate refusal |
| `client_error` | 1 (3 for an HTTP 400) | anything else |

Fleet-canonical table (`clicore/cierrors.ExitCodeFor`). mbx previously exited `1` for every failure (no `ExitCode()`); it now emits the canonical 2/3/4/5/6. **v0.4:** missing-credentials failures (`ErrNoCredentials`) were a bare untyped sentinel exiting `1`; now a typed `NoCredentialsError` (`Kind()` = `"auth_missing"`) exits `2` like any other auth failure. **v0.4 (W7):** transport-layer failures (dial errors, DNS misses, TLS handshake failures, client timeouts) are typed too — `kind: "timeout"` or `kind: "network"` in the error envelope — but still exit `1`, same as any other non-HTTP-status error; this doesn't add a new exit code, it just makes the existing `1` classifiable. **v0.4 (Wave 4):** the confirm gate was rebuilt on the fleet-shared `clicore/confirm` package — a refusal is a `*cierrors.APIError{Kind:"write_locked"}` (a different concrete type than mbx's own `*client.APIError`, but the same `errors.As(err, &interface{ ExitCode() int })` probe in `main.go` picks it up with no dispatch-code changes) and exits **6**, not the old bare exit `1`. **v0.4 (Wave 5):** exit `3` gained two purely client-side sources that were previously either untyped (exit 1) or not checked at all: a non-numeric positional id (`mbx databases get "1;DROP"`) is rejected before any network call, and a non-`https://`/non-local URL reaching `LoadCredentials` from ANY resolution path (not just `config add`) is rejected the same way. Since then exit `3` also covers SQL mistakes reported in a query's response body, configuration errors and usage errors (see the table above) — a malformed `config.toml` used to exit `2`, a usage error or a bad column name `1`.

A write refusal (no `--yes`/`--confirm`/`MBX_CONFIRM=1`) exits **6**. `--dry-run` bypasses the confirm requirement entirely and exits `0` after printing the would-be request.

## Schema Reality (verified 2026-05-08; extended 2026-07-20)

`ordini.stato` and `ordini.totale_ordine` don't exist. Additional findings from `mbx schema ordini`:

- The actual order-status column on `ordini` is `state` (varchar) with English values.
- Lifecycle timestamps live in dedicated columns (`pagato_il`, `spedito_il`, `confermato_il`, `annullato_il`, `customer_confirm_at`, etc.).
- No revenue column. Use `mbx ordini-kpi`'s `gmv` field, or `SUM(op.prezzo * op.quantita)` via `ordine_prodotti` joined on `ordini.id`, windowed on `customer_confirm_at` (placed orders — a `created_at` window over-counts ~2x). The old `JSON_EXTRACT(google_analytics_measures.request_data, ...)` recipe is **dead**: that table has since been dropped.

**v0.4 Wave 5** widened this from an `ordini`-only hardcoded check into a curated table covering three more tables (`internal/commands/gotchas.go` — run `mbx schema --gotchas` for the full list, always up to date):

- `prodotti.nome` exists but is ~87% NULL — the populated name column is `name` (100% filled), the opposite of what the Italian-named column suggests.
- `prodotti.prezzo_min`/`prezzo_max`/`prezzo_web` are ~97-99% NULL or zero — none is a reliable current-price signal.
- `pharmacy_product_listings` has no `price`/`quantity` column at all — it's a lean `id`/`pharmacy_code`/`minsan`/`fulfillment_type`/`created_at`/`updated_at` mapping only.
- `coupons.status = 1` alone does NOT mean a coupon is live — 99.5% of `status=1` rows have `published=false`; `published` and `visibility` gate usability separately.

These built-in entries describe the schema the tool was first written against. They carry no database id: they are bound to the project's default database (2 unless configured), so the lint and hints fire only for queries against that database. For a different schema, add your own entries under `[[projects.<p>.gotchas]]` in `config.toml` — an entry with the same db/table/column as a built-in replaces it.

## Sandbox

Under an agent sandbox (e.g. Claude Code's Bash tool), the Metabase host is usually outside the default network allowlist: run `mbx` with `dangerouslyDisableSandbox: true` or add the host to the allowlist. Forgetting this shows up as `kind: "network"`. The sandbox hint is not tied to any hardcoded host: it is added to a `network`-kind envelope (and to `config doctor`'s `remediation`) when mbx runs in agent mode (`CLAUDECODE=1` or `MBX_AGENT_MODE=1`) and the host of the failed request is not local, and it names that host. Outside agent mode, or against `localhost`/`127.0.0.1`/`::1`, a network failure carries no hint.
