package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nicolasacchi/mbx/internal/client"
	"github.com/nicolasacchi/mbx/internal/config"
	"github.com/nicolasacchi/mbx/internal/output"
)

var schemaGotchasFlag bool

var schemaCmd = &cobra.Command{
	Use:   "schema [table]",
	Short: "Print column list for a table (INFORMATION_SCHEMA shortcut), or the curated gotcha table (--gotchas)",
	Long: `Prints the column list for a MySQL/Postgres table by querying INFORMATION_SCHEMA.COLUMNS
on the target database (--database, default: the project's default database).

When the curated gotcha table has entries for that table, a stderr note names
the flagged columns and points at 'mbx schema --gotchas <table>'.

For databases without a usable INFORMATION_SCHEMA (ClickHouse, for one), use
'mbx tables list --database <id>' and 'mbx tables get <id>' instead — when
the query fails on a ClickHouse database, the error carries that hint.

--gotchas prints the curated (db, table, column) -> hint table instead of
running any query — no <table> positional arg required, or pass one to
filter to that table's entries. It makes no request: the table is the
built-in entries, bound to the project's default database, plus the
project's [[gotchas]] entries from config.toml. Same source of truth the
SQL lint warnings and the error-envelope hints read from — see
'mbx query --no-lint' for the lint side.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if schemaGotchasFlag {
			return runSchemaGotchas(cmd, args)
		}
		if len(args) != 1 {
			return validationErrorf("table argument required (or pass --gotchas to print the curated gotcha table)")
		}
		c, creds, err := getClient()
		if err != nil {
			return err
		}
		target, err := resolveDBTarget(c, creds)
		if err != nil {
			return err
		}
		db, table := target.ID, args[0]

		if cols := gotchaColumns(db, table); len(cols) > 0 {
			fmt.Fprintf(os.Stderr, "note: %s on DB %d has curated gotchas for: %s — run 'mbx schema --gotchas %s' for the hints\n",
				table, db, strings.Join(cols, ", "), table)
		}

		sanitized, err := sanitizeTableName(table)
		if err != nil {
			return err
		}
		sql := fmt.Sprintf(
			`SELECT COLUMN_NAME, DATA_TYPE, IS_NULLABLE, COLUMN_KEY, COLUMN_DEFAULT
			 FROM INFORMATION_SCHEMA.COLUMNS
			 WHERE TABLE_NAME = '%s'
			 ORDER BY ORDINAL_POSITION`,
			sanitized,
		)
		resp, err := runDataset(ctxBg(), c, db, sql, 0)
		if err != nil {
			return withHint(err, schemaFailureHint(c, target, err))
		}
		simplified := simplifyQueryResponse(resp, 0)
		return output.PrintData("schema.show", simplified, jsonFlag, jqFlag)
	},
}

// schemaFailureHint is the hint for a failed INFORMATION_SCHEMA lookup: when
// the target database is ClickHouse, the query shape is the problem and the
// table-metadata commands are the way to get a schema. "" otherwise.
//
// The engine is known for free when --database was a named alias (the live
// listing was fetched to resolve it). For a numeric id it takes a best-effort
// lookup through the cached live listing — only on this failure path, never
// on success, and only when the failure is one the engine could explain (the
// server answered: a query error or an HTTP error status). A transport or
// auth failure gets no lookup: it would fail the same way and tell us
// nothing.
func schemaFailureHint(c *client.Client, target dbEntry, err error) string {
	engine := target.Engine
	if engine == "" {
		switch kindOf(err, "") {
		case "network", "timeout", "auth_failed", "rate_limited":
			return ""
		}
		engine = lookupDB(c, target.ID).Engine
	}
	if !strings.EqualFold(engine, "clickhouse") {
		return ""
	}
	return fmt.Sprintf("database %d is ClickHouse — its schema is not available through this INFORMATION_SCHEMA lookup; use 'mbx tables list --database %d' and 'mbx tables get <id>'", target.ID, target.ID)
}

// runSchemaGotchas implements `mbx schema --gotchas [table]`: no network
// call, just a filtered/unfiltered render of the effective gotcha table
// (gotchas.go) — the built-in entries bound to the project's default
// database, plus the project's configured entries.
//
// Credentials are loaded best-effort, only for that default database and
// those entries: this command must work offline and before any credentials
// exist, so when they cannot be resolved it falls back to the built-ins on
// config.DefaultDatabase. A config problem other than "no credentials" is
// mentioned on stderr, since it means configured entries may be missing.
func runSchemaGotchas(cmd *cobra.Command, args []string) error {
	creds, err := config.LoadCredentials(urlFlag, apiKeyFlag, projectFlag)
	if err != nil {
		creds = nil
		var nc *config.NoCredentialsError
		if !errors.As(err, &nc) {
			fmt.Fprintf(os.Stderr, "note: showing the built-in gotchas for database %d only — the project profile could not be loaded: %v\n", config.DefaultDatabase, err)
		}
	}
	useGotchaProfile(creds)

	entries := effectiveGotchas()
	if len(args) == 1 {
		entries = gotchasForTable(args[0])
	}
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, map[string]any{
			"db":     e.DB,
			"table":  e.Table,
			"column": e.Column,
			"hint":   e.Hint,
		})
	}
	marshaled, err := json.Marshal(out)
	if err != nil {
		return err
	}
	return output.PrintData("schema.gotchas", marshaled, jsonFlag, jqFlag)
}

// tableNameRe is the allowlist for a bare SQL identifier: letters, digits,
// underscore, not starting with a digit — matches every real MySQL/Postgres
// table name in this schema and rejects everything else outright (W14).
// Replaces the pre-W14 sanitizeTableName, which STRIPPED disallowed
// characters (quotes/backslash/semicolon) instead of rejecting the input —
// stripping can silently change meaning (e.g. "ordini--comment" strips to
// "ordini--comment" unchanged, since '-' was never stripped, but a smuggled
// quote/backslash sequence could still be reshaped into something that
// parses differently than what the caller typed). Reject-not-strip means a
// malformed table name surfaces as a clear "invalid table name" error
// instead of a silently-mutated query.
var tableNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// sanitizeTableName validates a table name against the identifier allowlist
// before it's spliced into the INFORMATION_SCHEMA query, returning it
// unchanged on success or an error on any disallowed character (W14 —
// allowlist regex, reject not strip; see tableNameRe's doc comment).
func sanitizeTableName(s string) (string, error) {
	if !tableNameRe.MatchString(s) {
		return "", validationErrorf("invalid table name %q: must match %s", s, tableNameRe.String())
	}
	return s, nil
}

func init() {
	schemaCmd.Flags().BoolVar(&schemaGotchasFlag, "gotchas", false, "Print the curated (db, table, column) gotcha table instead of running a query; optionally filter to [table]")
}
