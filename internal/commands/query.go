package commands

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/output"
)

var (
	queryCSVFlag    bool
	queryRawFlag    bool
	queryNoLintFlag bool
	queryRowsFlag   int
)

const agentDefaultRows = 100

// metabaseServerRowCap is Metabase's own display-time truncation for
// unconstrained POST /api/dataset queries (qp/userland-query-with-default-constraints).
// It fires independently of mbx's --rows cap — see "row_cap_source" in the
// simplified output and simplifyQueryResponse below.
const metabaseServerRowCap = 2000

var queryCmd = &cobra.Command{
	Use:   "query <SQL>",
	Short: "Run a native SQL query (default --database 2)",
	Long: `Execute a native SQL query against a Metabase database.

Default --database 2 (Production Example Replica). Prefer the named alias
--database prod, because numeric ids can change. The ClickHouse DBs (35, 166)
are retired and unreachable. Run "mbx databases list" to see all options.

Output by default is a simplified shape {columns, rows, row_count, running_ms,
database_id}. Use --raw for the full Metabase response. Use --jq to filter,
e.g. --jq 'rows.0.0' for the first column of the first row.

When invoked under Claude Code (CLAUDECODE=1), defaults --rows 100 to keep
the agent context bounded. Pass --rows 0 to disable the cap, or --rows N
to override. When the result is capped, the JSON output gets a
"truncated": true marker with "row_cap_source": "client" (pipe-safe;
survives | jq).

Metabase ALSO caps unconstrained queries at 2,000 rows server-side. When
no client --rows cap applied and the result comes back at exactly 2,000
rows, mbx emits the same truncated marker with "row_cap_source": "server"
— this is a heuristic (a genuine 2,000-row result is indistinguishable),
so treat it as "may be truncated". Escape hatches: --csv (uncapped export
via the real Metabase export endpoint), LIMIT/OFFSET pagination, or
aggregation.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c, creds, err := getClient()
		if err != nil {
			return err
		}
		db, err := resolveDB(c, creds)
		if err != nil {
			return err
		}
		sql := args[0]

		if !queryNoLintFlag {
			lintSQLForGotchas(db, sql)
		}
		if db == 1 {
			fmt.Fprintln(os.Stderr, "warning: --database 1 does not exist on this Metabase instance (10 DBs live; run 'mbx databases list')")
		}

		// --csv routes through Metabase's real export endpoint (bypasses both
		// mbx's --rows cap and the server's 2,000-row display cap), so it's
		// handled entirely separately from the constrained /api/dataset path
		// below (W11).
		if queryCSVFlag {
			if cmd.Flags().Changed("rows") && queryRowsFlag > 0 {
				fmt.Fprintln(os.Stderr, "note: --csv exports are uncapped (bypasses mbx's --rows and Metabase's 2,000-row display cap); --rows is ignored")
			}
			csvBody := map[string]any{
				"query": map[string]any{
					"database": db,
					"type":     "native",
					"native": map[string]any{
						"query": sql,
					},
				},
				"format_rows": false,
			}
			rc, err := c.PostStream(ctxBg(), "/api/dataset/csv", csvBody)
			if err != nil {
				return withDB(err, db)
			}
			return streamExport(rc, db, sql)
		}

		// T2': resolve the row cap. Agent mode → 100, human mode → no cap,
		// explicit --rows N always wins, --rows 0 always disables.
		rowCap := resolveRowCap(cmd, queryRowsFlag)

		// Ask for one row more than the cap: N+1 rows back is the only exact
		// signal that the result was cut (exactly N rows means it was not).
		// --raw prints Metabase's response untouched, so it asks for exactly
		// N — there is no marker to compute and the extra row would leak.
		maxRows := 0
		if rowCap > 0 {
			maxRows = rowCap + 1
			if queryRawFlag {
				maxRows = rowCap
			}
		}

		resp, err := runDataset(ctxBg(), c, db, sql, maxRows)
		if err != nil {
			return err
		}

		if queryRawFlag {
			return output.PrintData("query.raw", resp, jsonFlag, jqFlag)
		}

		// Default: extract and pretty-print just the rows + cols.
		simplified := simplifyQueryResponse(resp, rowCap)
		return output.PrintData("query.simplified", simplified, jsonFlag, jqFlag)
	},
}

func init() {
	queryCmd.Flags().BoolVar(&queryCSVFlag, "csv", false, "Output as CSV (RFC 4180; NULL → empty)")
	queryCmd.Flags().BoolVar(&queryRawFlag, "raw", false, "Print the raw Metabase response (default: simplified rows+cols)")
	queryCmd.Flags().BoolVar(&queryNoLintFlag, "no-lint", false, "Suppress schema-gotcha warnings (run 'mbx schema --gotchas' for the curated list)")
	queryCmd.Flags().IntVar(&queryRowsFlag, "rows", 0, "Agent/client row cap (0 = unlimited; agent mode auto-defaults to 100). Separate from Metabase's own 2,000-row server display cap, which is detected heuristically and bypassed by --csv")
}

// resolveRowCap returns the client row cap for a command with a --rows flag
// (query, cards execute): the flag when given, else 100 in agent mode, else
// 0 (no cap).
func resolveRowCap(cmd *cobra.Command, flagValue int) int {
	if !cmd.Flags().Changed("rows") && agentMode() {
		return agentDefaultRows
	}
	return flagValue
}

// simplifyQueryResponse reshapes a Metabase /api/dataset response into the
// flatter {columns, rows, row_count, running_ms, database_id} form for a
// query that was sent with rowCap+1 as its max-results constraint (or with
// no constraint when rowCap <= 0, in which case Metabase's own 2,000-row
// display cap applies). See simplifyResponse.
func simplifyQueryResponse(resp []byte, rowCap int) []byte {
	return simplifyResponse(resp, rowCap, rowCap <= 0)
}

// simplifyResponse is the shared reshaper. At most rowCap rows are returned
// (rowCap <= 0: all of them) and row_count is the number of rows returned.
// Two independent truncation signals can fire, distinguished by
// "row_cap_source" so agents can tell them apart:
//   - "client": mbx's own --rows cap cut the result — more than rowCap rows
//     came back and the extra ones were dropped. Exact: a result of exactly
//     rowCap rows is not marked.
//   - "server": serverCapPossible (nothing overrode Metabase's display cap)
//     and the result has exactly metabaseServerRowCap rows. This is a
//     heuristic — a genuine 2,000-row result is indistinguishable from a
//     truncated one — so it's intentionally pessimistic ("may be").
//
// Both markers survive `| jq` (the stderr warning may not).
func simplifyResponse(resp []byte, rowCap int, serverCapPossible bool) []byte {
	cols := gjson.GetBytes(resp, "data.cols.#.name").Array()
	rowsRes := gjson.GetBytes(resp, "data.rows")
	rowsRaw := json.RawMessage("[]")
	rowCount := gjson.GetBytes(resp, "row_count").Int()
	clientCut := false
	if rowsRes.IsArray() {
		rows := rowsRes.Array()
		rowsRaw = json.RawMessage(rowsRes.Raw)
		if rowCap > 0 && len(rows) > rowCap {
			clientCut = true
			rows = rows[:rowCap]
			parts := make([]string, len(rows))
			for i, r := range rows {
				parts[i] = r.Raw
			}
			rowsRaw = json.RawMessage("[" + strings.Join(parts, ",") + "]")
		}
		rowCount = int64(len(rows))
	}

	out := map[string]any{
		"columns":     gjsonResultStrings(cols),
		"rows":        rowsRaw,
		"row_count":   rowCount,
		"running_ms":  gjson.GetBytes(resp, "running_time").Int(),
		"database_id": gjson.GetBytes(resp, "database_id").Int(),
	}
	switch {
	case clientCut:
		out["truncated"] = true
		out["row_cap"] = rowCap
		out["row_cap_source"] = "client"
		fmt.Fprintf(os.Stderr, "warning: result capped at --rows %d; pass --rows 0 for unlimited\n", rowCap)
	case serverCapPossible && rowCount == metabaseServerRowCap:
		out["truncated"] = true
		out["row_cap"] = metabaseServerRowCap
		out["row_cap_source"] = "server"
		fmt.Fprintf(os.Stderr, "warning: result may be server-truncated at Metabase's %d-row display cap (a genuine %d-row result looks identical, so this is a heuristic) — escape hatches: --csv (uncapped export), LIMIT/OFFSET pagination, or aggregation\n", metabaseServerRowCap, metabaseServerRowCap)
	}

	marshaled, err := json.Marshal(out)
	if err != nil {
		return resp
	}
	return marshaled
}

func gjsonResultStrings(rs []gjson.Result) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.String()
	}
	return out
}
