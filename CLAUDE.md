# mbx

Go CLI for the Metabase API. [README.md](README.md) describes the behaviour for users; keep it in step with the code. This file is for changes to the code.

## Checks

```bash
gofmt -l . && go vet ./... && make test && make lint
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
```

CI runs the same. Tests use `httptest` servers only: `TestMain` in `internal/commands` clears the environment and the config directory, so a test never reaches a real instance.

## Rule: nothing about a real installation

This repository is public. No real table, column, card, database, host or project name, no id of a real instance, no figure and no date of a check on one: not in code, help, tests, docs or commit messages. Use `orders`, `products`, `status`, `metabase.example.com`. Knowledge about a database belongs in the private files (`config.LoadPrivate`, README "Private files"), and defaults belong in the configuration.

## Layout

| Path | Content |
|---|---|
| `cmd/mbx` | main: exit code from the error (`ExitCode()`), envelope |
| `internal/client` | HTTP: retries, dry run, error types and kinds |
| `internal/commands` | one file per command group |
| `internal/commands/rows.go` | row limits and the marks of a cut answer, for every command that returns rows |
| `internal/commands/listrows.go` | short rows and the row limit of the `list` commands |
| `internal/commands/missingname.go`, `sqlscope.go` | hint for an unknown column or table |
| `internal/commands/dbalias.go`, `root.go` | which database a command uses |
| `internal/config`, `internal/aliases` | files in the config directory |
| `internal/output` | JSON, `--jq`, tables |

## Behaviour to keep

- **Retries.** Transport errors are retried for idempotent methods and read-only POSTs (`PostQuery`); 5xx for idempotent methods, and for read-only POSTs only 503. Writes are never retried on either. 429 is retried for all. A timeout is never retried.
- **Dry run** is enforced in the client: a request that is not read-only returns `client.ErrDryRun`. Send read-only POSTs with `PostQuery`. `TestDryRun_WholeTreeSendsNoWrites` walks all commands.
- **Writes** pass through `gate()`. `dashboards add-card` sends back every existing dashcard as raw JSON; one that is missing in the PUT is deleted.
- **A failed query can have status 200 or 202**, with the error in the body: check `datasetBodyError`. The export endpoints do the same, see `streamOrEnvelope`.
- **Rows.** Current Metabase ignores `constraints`, so mbx asks for one row more than wanted and trims. Never say that an answer is whole when it may be cut.
- **Hints** must be true: no claim when the list of names is cut or a query is not understood.
- **Input** that goes into a URL or SQL is checked against an allowlist and rejected, not stripped.
- **stderr**: warnings, the database when the caller did not give an id, and the error envelope. stdout is data only.
- **A column map** in `internal/output/table.go` that does not fit the data falls back to JSON.

## Release

`make install` builds with the version from the tag. The release is a tag `vX.Y.Z` on `main`.
