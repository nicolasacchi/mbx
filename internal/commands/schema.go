package commands

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nicolasacchi/mbx/internal/output"
)

var schemaGotchasFlag bool

var schemaCmd = &cobra.Command{
	Use:   "schema [table]",
	Short: "Print column list for a table (INFORMATION_SCHEMA shortcut), or the curated gotcha table (--gotchas)",
	Long: `Prints the column list for a MySQL/Postgres table by querying INFORMATION_SCHEMA.COLUMNS.

If gotchas.toml has a [[notes]] entry for the database and table, its text is
printed first, as a header note on stderr.

For databases without INFORMATION_SCHEMA, use 'mbx tables list --database <id>'
and 'mbx tables get <id>'.

--gotchas prints the curated (db, table, column) -> hint table instead of
running any query — no <table> positional arg required, or pass one to
filter to that table's entries. Same source of truth the SQL lint warnings
and the error-envelope hints read from — see 'mbx query --no-lint'
for the lint side.

The entries come from gotchas.toml next to config.toml:
$XDG_CONFIG_HOME/mbx/gotchas.toml, or ~/.config/mbx/gotchas.toml. mbx only
reads it. Entry format:

` + gotchasExample,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if schemaGotchasFlag {
			return runSchemaGotchas(args)
		}
		if len(args) != 1 {
			return fmt.Errorf("table argument required (or pass --gotchas to print the curated gotcha table)")
		}
		c, creds, err := getClient()
		if err != nil {
			return err
		}
		table, err := sanitizeTableName(args[0])
		if err != nil {
			return err
		}
		db, err := resolveDB(c, creds)
		if err != nil {
			return err
		}
		if d, ok := lookupDB(c, db); ok && strings.EqualFold(d.Engine, "clickhouse") {
			return &validationError{msg: fmt.Sprintf("%s is a ClickHouse database, whose INFORMATION_SCHEMA is different: use 'mbx tables list --database %d' and 'mbx tables get <id>' instead", d.Name, db)}
		}

		for _, n := range sharedGotchas().Notes {
			if n.DB == db && n.Table == table {
				fmt.Fprintf(os.Stderr, "note: %s\n", n.Note)
			}
		}

		body := map[string]any{
			"database": db,
			"type":     "native",
			"native": map[string]any{
				"query": fmt.Sprintf(
					`SELECT COLUMN_NAME, DATA_TYPE, IS_NULLABLE, COLUMN_KEY, COLUMN_DEFAULT
					 FROM INFORMATION_SCHEMA.COLUMNS
					 WHERE TABLE_NAME = '%s'
					 ORDER BY ORDINAL_POSITION`,
					table,
				),
			},
		}
		resp, err := c.PostQuery(ctxBg(), "/api/dataset", body)
		if err != nil {
			return err
		}
		if err := datasetBodyError(resp); err != nil {
			return fmt.Errorf("query error: %w", err)
		}
		simplified := simplifyQueryResponse(resp, rowLimit{fromHost: "query INFORMATION_SCHEMA.COLUMNS with 'mbx query --csv'"})
		return output.PrintData("schema.show", simplified, jsonFlag, jqFlag)
	},
}

// runSchemaGotchas implements `mbx schema --gotchas [table]`: no network
// call, just a filtered/unfiltered render of gotchas.toml (gotchas.go).
// --database is ignored: every entry carries its own db in the output.
func runSchemaGotchas(args []string) error {
	g, path, err := loadGotchas()
	if err != nil {
		return err
	}
	entries := g.Gotchas
	if len(entries) == 0 {
		fmt.Fprintf(os.Stderr, "no gotchas configured — %s is missing or has no [[gotchas]] entries. Entry format:\n\n%s\n", path, gotchasExample)
	}
	if len(args) == 1 {
		entries = gotchasForTable(entries, args[0])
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

// tableNameRe admits a plain identifier. Anything else is rejected, not
// stripped, before it is put into the INFORMATION_SCHEMA query.
var tableNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// sanitizeTableName returns s unchanged, or an error.
func sanitizeTableName(s string) (string, error) {
	if !tableNameRe.MatchString(s) {
		return "", fmt.Errorf("invalid table name %q: must match %s", s, tableNameRe.String())
	}
	return s, nil
}

func init() {
	schemaCmd.Flags().BoolVar(&schemaGotchasFlag, "gotchas", false, "Print the curated (db, table, column) gotcha table instead of running a query; optionally filter to [table]")
}
