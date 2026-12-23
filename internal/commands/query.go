package commands

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/client"
	"github.com/nicolasacchi/mbx/internal/output"
)

var (
	queryCSVFlag    bool
	queryRawFlag    bool
	queryNoLintFlag bool
	queryRowsFlag   int
)

const agentDefaultRows = 100

var queryCmd = &cobra.Command{
	Use:   "query <SQL>",
	Short: "Run a native SQL query",
	Long: `Execute a native SQL query against a Metabase database: the one given
with --database, or the configured default. Prefer a database name or an alias
from config.toml ([databases.prod] makes --database prod work), because ids
can change. "mbx databases list" shows all of them.

The SQL is a positional argument; --sql "<SQL>" is accepted as an alias.

Output by default is a simplified shape {columns, rows, row_count, running_ms,
database_id}. Use --raw for the Metabase response. Use --jq to filter, e.g.
--jq 'rows.0.0' for the first column of the first row.

--rows N gives at most N rows. Under an agent (CLAUDECODE=1) the default is
100; --rows 0 lifts it. Metabase itself stops at 2,000 rows by default.

An answer that is or may be cut has "truncated": true, "row_cap",
"row_cap_source" and "truncated_reason", and a warning on stderr:
  client  mbx left out rows beyond --rows: there are more
  server  Metabase stopped at its own limit: there may be more, because a
          result of exactly that size looks the same
Without these fields nothing is missing as far as Metabase tells. To get more
rows use --csv (the export limit is about a million rows), or page with LIMIT
and OFFSET, or aggregate.`,
	Args: queryArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if queryRowsFlag < 0 {
			return &validationError{msg: fmt.Sprintf("invalid --rows %d: use 0 for no limit", queryRowsFlag)}
		}
		c, creds, err := getClient()
		if err != nil {
			return err
		}
		db, err := resolveDB(c, creds)
		if err != nil {
			return err
		}
		sql := querySQL(cmd, args)

		if !queryNoLintFlag {
			lintSQLForGotchas(db, sql)
		}

		// --csv uses Metabase's export endpoint, which has no display limit.
		if queryCSVFlag {
			limit := rowLimit{more: "--csv without --rows gives all rows"}
			if cmd.Flags().Changed("rows") {
				limit.rows = queryRowsFlag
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
				// An export failure gets the same envelope as any other.
				emitErrorEnvelope(err, c, db, sql)
				return err
			}
			return streamOrEnvelope(rc, c, db, sql, limit)
		}

		limit := rowLimit{
			rows:     queryRowsFlag,
			more:     "--rows 0 lifts mbx's limit, --csv gives all rows",
			fromHost: "--csv gives all rows, or page with LIMIT and OFFSET, or aggregate",
		}
		if !cmd.Flags().Changed("rows") && agentMode() {
			limit.rows = agentDefaultRows
		}

		body := map[string]any{
			"database": db,
			"type":     "native",
			"native": map[string]any{
				"query": sql,
			},
		}
		if cons := limit.constraints(); cons != nil {
			body["constraints"] = cons
		}

		resp, err := c.PostQuery(ctxBg(), "/api/dataset", body)
		if err != nil {
			emitErrorEnvelope(err, c, db, sql)
			return err
		}

		// Surface query-level errors (Metabase returns 200 with error in body).
		if errStr := gjson.GetBytes(resp, "error").String(); errStr != "" {
			emitErrorEnvelopeFromBody(errStr, gjson.GetBytes(resp, "error_type").String(), c, db, sql)
			return fmt.Errorf("query error: %s", errStr)
		}

		if queryRawFlag {
			resp, cut := limit.apply(resp)
			return output.PrintData("query.raw", markRaw(resp, cut), jsonFlag, jqFlag)
		}

		// Default: extract and pretty-print just the rows + cols.
		simplified := simplifyQueryResponse(resp, limit)
		return output.PrintData("query.simplified", simplified, jsonFlag, jqFlag)
	},
}

// addQuerySQLFlag registers --sql, an alias for the positional SQL ('cards
// create' takes its SQL that way, so it is a common guess here).
func addQuerySQLFlag(cmd *cobra.Command) {
	cmd.Flags().String("sql", "", "SQL to run; alias for the positional argument (give one, not both)")
}

func queryArgs(cmd *cobra.Command, args []string) error {
	if !cmd.Flags().Changed("sql") {
		return cobra.ExactArgs(1)(cmd, args)
	}
	if len(args) > 0 {
		return fmt.Errorf("give the SQL as the positional argument or with --sql, not both")
	}
	return nil
}

func querySQL(cmd *cobra.Command, args []string) string {
	if cmd.Flags().Changed("sql") {
		sql, _ := cmd.Flags().GetString("sql")
		return sql
	}
	return args[0]
}

func init() {
	addQuerySQLFlag(queryCmd)
	queryCmd.Flags().BoolVar(&queryCSVFlag, "csv", false, "Output as CSV (RFC 4180; NULL → empty)")
	queryCmd.Flags().BoolVar(&queryRawFlag, "raw", false, "Print the Metabase response with its metadata (default: simplified rows+cols)")
	queryCmd.Flags().BoolVar(&queryNoLintFlag, "no-lint", false, "Suppress schema-gotcha warnings (run 'mbx schema --gotchas' for the curated list)")
	queryCmd.Flags().IntVar(&queryRowsFlag, "rows", 0, "Give at most this many rows (0 = no limit; default 100 under an agent). Metabase's own limit, 2,000 by default, still holds without --csv")
}

// simplifyQueryResponse reshapes a query answer into a flatter form, cut to
// limit. row_count is the number of rows shown.
func simplifyQueryResponse(resp []byte, limit rowLimit) []byte {
	resp, cut := limit.apply(resp)
	rows := gjson.GetBytes(resp, "data.rows")
	out := struct {
		Columns    []string        `json:"columns"`
		DatabaseID int64           `json:"database_id"`
		RowCount   int             `json:"row_count"`
		*rowCut                    // before the rows, where a reader of a long answer sees it
		Rows       json.RawMessage `json:"rows"`
		RunningMS  int64           `json:"running_ms"`
	}{
		Columns:    gjsonResultStrings(gjson.GetBytes(resp, "data.cols.#.name").Array()),
		DatabaseID: gjson.GetBytes(resp, "database_id").Int(),
		RowCount:   len(rows.Array()),
		rowCut:     cut,
		Rows:       json.RawMessage(rows.Raw),
		RunningMS:  gjson.GetBytes(resp, "running_time").Int(),
	}
	if !rows.IsArray() {
		out.Rows, out.RowCount = json.RawMessage("[]"), 0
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

// errorEnvelope is printed as one JSON line on stderr before the human-readable
// error, so that a program can dispatch on kind.
type errorEnvelope struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
	Table   string `json:"table,omitempty"`
	Column  string `json:"column,omitempty"`
	Hint    string `json:"hint,omitempty"`
	DB      int    `json:"db,omitempty"`
}

func emitErrorEnvelope(err error, c *client.Client, db int, sql string) {
	env := errorEnvelope{Kind: "client_error", Message: err.Error(), DB: db}
	// errors.As, because the client wraps its errors.
	var k interface{ Kind() string }
	if errors.As(err, &k) {
		env.Kind = k.Kind()
	}
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		switch env.Kind {
		case "unknown_column", "unknown_table":
			// Current Metabase answers a bad name with HTTP 400.
			if missing, ok := client.ParseMissingName(apiErr.Detail()); ok {
				explainMissing(&env, missing, c, sql)
			}
		case "network":
			if hint := networkFailureHint(apiErr.URL); hint != "" {
				env.Hint = hint
			}
		}
	}
	emitEnvelope(env)
}

func emitErrorEnvelopeFromBody(errMsg, errType string, c *client.Client, db int, sql string) {
	env := errorEnvelope{Message: errMsg, DB: db}
	missing, known := client.ParseMissingName(errMsg)
	switch {
	case known:
		env.Kind = missing.Kind
		explainMissing(&env, missing, c, sql)
	case errType == "invalid-query":
		env.Kind = "invalid_query"
	default:
		env.Kind = "query_error"
	}
	emitEnvelope(env)
}

func emitEnvelope(env errorEnvelope) {
	wrapped := map[string]errorEnvelope{"error": env}
	b, err := json.Marshal(wrapped)
	if err != nil {
		return
	}
	fmt.Fprintln(os.Stderr, string(b))
}

// streamOrEnvelope copies an export to stdout. Metabase's export endpoints
// answer 200 with a JSON error body when the query itself fails, so a body that
// starts with '{' is read whole and checked for an "error" key first; real data
// may start with '{' too, and then goes out unchanged. limit counts CSV
// records. Always closes rc.
func streamOrEnvelope(rc io.ReadCloser, c *client.Client, db int, sql string, limit rowLimit) error {
	defer func() { _ = rc.Close() }()
	br := bufio.NewReader(rc)
	var src io.Reader = br
	if peek, _ := br.Peek(1); len(peek) == 1 && peek[0] == '{' {
		body, readErr := io.ReadAll(br)
		if errStr := gjson.GetBytes(body, "error").String(); errStr != "" {
			if verboseFlag {
				fmt.Fprintf(os.Stderr, "mbx: error body: %s\n", body)
			}
			emitErrorEnvelopeFromBody(errStr, gjson.GetBytes(body, "error_type").String(), c, db, sql)
			return fmt.Errorf("query error: %s", errStr)
		}
		src = bytes.NewReader(body)
		if readErr != nil {
			src = io.MultiReader(src, failingReader{readErr})
		}
	}
	if limit.rows <= 0 {
		_, err := io.Copy(os.Stdout, src)
		return streamFailure(err, c, db, sql)
	}
	limiter := &csvLimiter{r: src, left: limit.rows + 1}
	_, err := io.Copy(os.Stdout, limiter)
	if err == nil && limiter.more {
		limit.trimmed()
	}
	return streamFailure(err, c, db, sql)
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

// streamFailure reports an export that broke off midway. stdout already holds
// part of it, so the envelope and the exit code are the only signs.
func streamFailure(err error, c *client.Client, db int, sql string) error {
	var apiErr *client.APIError
	if errors.As(err, &apiErr) { // not a failure to write to stdout
		emitErrorEnvelope(err, c, db, sql)
	}
	return err
}
