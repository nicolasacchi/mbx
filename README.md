# mbx

Command-line client for the [Metabase API](https://www.metabase.com/docs/latest/api-documentation), made for scripts and AI agents. One Go binary: JSON output, `--jq` filters (gjson syntax), short error messages, writes only with `--yes`.

## Install

```bash
git clone https://github.com/nicolasacchi/mbx.git
cd mbx
make install   # needs Go; installs into $GOBIN or ~/go/bin
```

This is the supported way: `make` puts the version into the binary.

## Quick start

```bash
export METABASE_URL='https://metabase.example.com'
export METABASE_API_KEY='mb_...'      # Admin settings > Authentication > API keys

mbx config doctor                     # checks the address, the key and its permissions
mbx databases list                    # ids, names and engines
export MBX_DEFAULT_DB=2               # or default_db in config.toml, see below

mbx query "SELECT COUNT(*) FROM orders" --jq 'rows.0.0'
mbx schema orders                     # the columns of a table
mbx search "orders" --models card
mbx cards execute 101
```

`mbx <command> --help` describes each command and its flags. The global flags are only named there: `mbx --help` describes them.

## Commands

| Command | What it does |
|---|---|
| `config` | `doctor`, `show`, `path`, `add` |
| `query` | runs native SQL; `--csv` uses the export endpoint |
| `schema` | columns of a table (MySQL and Postgres); `--gotchas` prints your own notes |
| `databases` | `list`, `get` |
| `tables` | `list` (of one database; `--database 0` for all), `get` |
| `cards` | `list`, `get`, `metadata`, `execute`, `export`, `revisions`, `dashboards`, `create` |
| `dashboards` | `list`, `get`, `cards`, `related`, `revisions`, `subscriptions`, `create`, `add-card` |
| `collections` | `list`, `items` (an id, or `root` for the top level) |
| `search` | cards, dashboards, collections, models |
| `users` | `list` |
| `activity` | `recent`: the last query executions, see [Activity](#activity) |
| `aliases` | `list`, `sync`, `set`: local names for card ids |
| `playground` | prints the address of the SQL editor with the query filled in |
| `overview` | databases with a health check, aliased cards, current user |

## Configuration

`mbx config path` prints the location of `config.toml`: `$XDG_CONFIG_HOME/mbx/` or `~/.config/mbx/`.

```toml
default_project = "main"
default_db = "prod"            # used when the project has none, or without a project

[projects.main]
url = "https://metabase.example.com"
api_key = "mb_..."
write_api_key = "mb_..."       # optional, a separate key for writes
default_db = 2                 # optional

[databases.prod]               # makes --database prod work, in every project
name = "Shop Replica"          # as printed by `mbx databases list`
engine = "mysql"               # optional, settles two databases with one name
```

**Credentials.** For each field the first one found wins: the flags `--url` and `--api-key`; `METABASE_URL` and `METABASE_API_KEY`; the project (`--project`, else `default_project`). Writes prefer `MBX_WRITE_API_KEY` or `write_api_key`. The address must be `https://`, or `http://` for the local machine.

**Database.** `query`, `schema`, `tables list`, `playground` and `cards create` need a database. The first one found wins: `--database`; `MBX_DEFAULT_DB`; `default_db` of the project; `default_db` at the top. With none of them the command stops and says how to set one. The value is a numeric id, the name of a database, or an alias from `[databases.<alias>]`. Names and aliases are looked up on the server at each run, so they survive a change of id, and a retired database gives an error with the current list. Without `--database`, mbx prints the one it used on stderr (`database: 2`); `--verbose` always prints it.

## Rows

`--rows N` gives at most N rows. The default is no limit, and 100 under an agent (`CLAUDECODE=1` or `MBX_AGENT_MODE=1`). Metabase has a limit of its own for queries, 2,000 rows by default. An answer that is or may be cut has these fields, and a warning on stderr:

| Field | Value |
|---|---|
| `truncated` | `true` |
| `row_cap` | the limit that was reached |
| `row_cap_source` | `client`: mbx left out rows beyond `--rows`, there are more. `server`: Metabase stopped at its limit, there **may** be more, because a result of exactly that size looks the same |
| `truncated_reason` | the same in words |

`row_count` is the number of rows shown. `--raw` keeps the answer of the server, trimmed to `--rows`, with the same fields in front. `cards execute` and `activity recent` mark their answers in the same way.

To get more rows use `--csv`, or `cards export`: the limit of the export is about a million rows. `--csv --rows N` stops after N records and says so on stderr only, because a CSV has no place for a mark.

**Lists.** `cards list`, `tables list`, `dashboards list` and `collections list` print a few fields of each row (id, name, collection or schema, database, dates) and name the others on stderr. `--full` prints every field of every row. `--rows N` limits them as above, with 100 as the default under an agent. `--jq` filters every field of every row, so `--jq '#'` counts all rows and `--jq '#.collection.slug'` works without `--full`; whole rows in its result (`#(archived==true)#`) are printed short, and the limit applies to the result. A cut list says so on stderr only, because it is a bare array.

## Errors

The first line on stderr that starts with `{"error":` is one JSON object for programs; a readable line follows.

```
$ mbx query "SELECT status_text FROM orders"
{"error":{"kind":"unknown_column","table":"orders","column":"status_text","hint":"…","db":2}}
```

For an unknown column or table of a MySQL or Postgres database, mbx reads the list of names from the server (one or two extra queries, only after the failure) and puts what it found in `hint`: similar names, or the tables of the query that do have the column. The hint claims nothing when the list is not complete.

| Exit code | Meaning | `kind` |
|---|---|---|
| 0 | success | |
| 1 | network, timeout, server or other failure; also a failed query that the server reports inside a successful answer, whatever its `kind` | `network`, `timeout`, `server_error`, `client_error`, `query_error`, `invalid_query`, `database_unreachable` |
| 2 | missing or rejected credentials | `auth_missing`, `auth_failed` |
| 3 | invalid request or argument | `validation`, `unknown_column`, `unknown_table` |
| 4 | not found | `not_found` |
| 5 | rate limited | `rate_limited` |
| 6 | write without `--yes` | `write_locked` |

A query that reaches `--timeout` (60 seconds by default) is not sent again.

Under an agent sandbox the Metabase host is often not reachable. The envelope then has kind `network` and a hint that names the host.

## Writes

`cards create`, `dashboards create` and `dashboards add-card` need `--yes` (or `--confirm`, or `MBX_CONFIRM=1`). `--dry-run` prints the request and does not send it; `aliases sync` and `aliases set` then leave `aliases.toml` as it is.

`dashboards add-card` reads the dashboard, adds one card and writes the whole set back, because the API replaces it. This is not atomic: a change made by somebody else between the read and the write is lost.

## Private files

What mbx knows about *your* database is not in the binary. It comes from optional files next to `config.toml`, which mbx only reads. Keep them mode `0600` and out of public repositories. An unknown key or a missing field is an error that names the file.

### `gotchas.toml`

Columns that do not exist but look as if they should, or that exist and mislead. `query` warns before it runs a query with such a column (`--no-lint` turns this off), an `unknown_column` error uses the hint, and `mbx schema --gotchas [table]` prints the list. An invalid file costs `query` and `schema <table>` one warning, not the command.

```toml
[[gotchas]]
db = 2                         # numeric database id
table = "orders"
column = "status_text"
hint = "no such column: use 'status'"

[[notes]]                      # optional, printed by `mbx schema orders`
db = 2
table = "orders"
note = "One row per order; the lines are in order_items."
```

### `alias-seeds.toml`

`mbx aliases sync` searches each card by name and stores its id in `aliases.toml`, so that `mbx cards execute orders-by-status` works. Aliases that are not in the seeds are kept.

```toml
[[seeds]]
alias = "orders-by-status"
search = "Orders per status"
```

## Activity

`mbx activity recent` reads the table `query_execution` of Metabase's own application database (Postgres). It works only if that database is itself a data source of your instance. Name it as the alias `internal`, or pass `--database`:

```toml
[databases.internal]
name = "Application DB"
```

## `--jq`

The filter is a [gjson path](https://github.com/tidwall/gjson/blob/master/SYNTAX.md), not jq.

| Path | Result |
|---|---|
| `rows.0.0` | first column of the first row |
| `0.id` | `id` of the first element |
| `#.name` | `name` of every element |
| `#.{id:id,name:name}` | two fields of every element |
| `#(archived==false)#` | elements that match |

## Upgrading

From a version before v0.7.0:

- There is no built-in default database. Set `default_db` or `MBX_DEFAULT_DB`.
- `query` and `schema` give no notes until `gotchas.toml` exists, and `aliases sync` changes nothing until `alias-seeds.toml` exists. An existing `aliases.toml` keeps working.
- `activity recent` needs the alias `internal` or `--database`.
- The command for business figures is gone; use `query` or a saved question.
- `--rows` is exact, also with `--raw` and `--csv`. `row_count` counts the rows shown.

## License

MIT, see [LICENSE](LICENSE).
