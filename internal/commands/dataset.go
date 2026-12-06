package commands

// The single path every native-query call goes through. Metabase answers
// POST /api/dataset and POST /api/card/:id/query with HTTP 202 even when the
// query failed — the failure is in the body
// ({"status":"failed","error":"...","error_type":"invalid-query"}) — so a
// caller that only checks the HTTP status prints an empty result and exits 0
// for a dead database or a broken query. runDataset/runCardQuery inspect the
// body and return a typed *queryError instead.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/client"
)

// queryError is a query failure reported inside a 2xx response body. It is
// what the error envelope (envelope.go) renders with table/column/hint/db,
// and what maps a SQL mistake to the validation exit code.
//
// Kind is one of unknown_column, unknown_table, invalid_query, query_error.
type queryError struct {
	Kind    string
	Message string
	Table   string
	Column  string
	Hint    string
	DB      int
}

func (e *queryError) Error() string { return "query error: " + e.Message }

// ExitCode is 3 (validation) for a failure the caller can fix by changing
// the query, 1 for anything else (a dead database, a driver error).
func (e *queryError) ExitCode() int {
	switch e.Kind {
	case "unknown_column", "unknown_table", "invalid_query":
		return 3
	}
	return 1
}

var (
	reUnknownColumn = regexp.MustCompile(`Unknown column ['"]([^'"]+)['"]`)
	reUnknownTable  = regexp.MustCompile(`Table ['"]?([^'" ]+)['"]? doesn't exist`)
	reFromTable     = regexp.MustCompile(`(?i)\bfrom\s+([a-zA-Z_][a-zA-Z0-9_]*)`)
)

// newQueryError classifies a body-level failure message. db and sql are
// best-effort context (0 / "" when unknown, e.g. a saved question): they feed
// the table guess and the curated gotcha hint.
func newQueryError(errMsg, errType string, db int, sql string) *queryError {
	qe := &queryError{Message: errMsg, DB: db}
	switch {
	case strings.Contains(errMsg, "Unknown column"):
		qe.Kind = "unknown_column"
		if m := reUnknownColumn.FindStringSubmatch(errMsg); len(m) > 1 {
			qe.Column = m[1]
		}
		qe.Table = guessTableFromSQL(sql)
		qe.Hint = gotchaHint(db, qe.Table, qe.Column)
	case strings.Contains(errMsg, "doesn't exist"):
		qe.Kind = "unknown_table"
		if m := reUnknownTable.FindStringSubmatch(errMsg); len(m) > 1 {
			qe.Table = m[1]
		}
	case errType == "invalid-query":
		qe.Kind = "invalid_query"
	default:
		qe.Kind = "query_error"
	}
	return qe
}

// bodyQueryError returns the failure carried in a 2xx query response body,
// or nil when the query succeeded. A failure is a non-empty "error" or
// "status":"failed" (Metabase reports a database whose connection cannot be
// opened that way).
func bodyQueryError(resp []byte, db int, sql string) *queryError {
	msg := gjson.GetBytes(resp, "error").String()
	if msg == "" {
		if gjson.GetBytes(resp, "status").String() != "failed" {
			return nil
		}
		msg = "query status failed"
	}
	return newQueryError(msg, gjson.GetBytes(resp, "error_type").String(), db, sql)
}

// runDataset runs a native SQL query through POST /api/dataset and returns
// the raw response. maxRows > 0 asks Metabase to cap the result at that many
// rows (constraints.max-results / max-results-bare-rows); 0 leaves Metabase's
// own defaults in place. An HTTP-level error comes back with the database id
// attached for the envelope; a failure in the body comes back as *queryError.
func runDataset(ctx context.Context, c *client.Client, db int, sql string, maxRows int) ([]byte, error) {
	body := map[string]any{
		"database": db,
		"type":     "native",
		"native":   map[string]any{"query": sql},
	}
	if maxRows > 0 {
		body["constraints"] = map[string]any{
			"max-results":           maxRows,
			"max-results-bare-rows": maxRows,
		}
	}
	resp, err := c.PostQuery(ctx, "/api/dataset", body)
	if err != nil {
		return nil, withDB(err, db)
	}
	if qe := bodyQueryError(resp, db, sql); qe != nil {
		return nil, qe
	}
	return resp, nil
}

// runCardQuery runs a saved question through POST /api/card/:id/query — the
// runDataset equivalent for cards. body is the parameters body from
// buildCardQueryBody ({} for the card's defaults). The SQL is not known here;
// the database id is taken from the response when Metabase includes it.
func runCardQuery(ctx context.Context, c *client.Client, cardID int, body map[string]any) ([]byte, error) {
	resp, err := c.PostQuery(ctx, fmt.Sprintf("/api/card/%d/query", cardID), body)
	if err != nil {
		return nil, err
	}
	if qe := bodyQueryError(resp, int(gjson.GetBytes(resp, "database_id").Int()), ""); qe != nil {
		return nil, qe
	}
	return resp, nil
}

// streamExport drains an already-successful (2xx) PostStream response to
// stdout, or returns a *queryError when the body turns out to be a failure
// dressed up as a 200. Shared by query --csv and cards export: Metabase's
// export endpoints (/api/dataset/csv, /api/card/:id/query/:format) respond
// 200 OK with a JSON error body instead of real export data when the
// underlying query fails (e.g. a bad column) — PostStream only classifies
// non-2xx as an error, so without this check the JSON error payload would
// stream to stdout as if it were export data, exit 0. Always closes rc.
//
// A genuine export body CAN legitimately start with '{' — a CSV column
// literally named "{x}", or a json-format export that opens with an object —
// so a '{'-leading body is inspected for a failure (bodyQueryError) rather
// than assumed to be one; anything '{'-leading without it streams through
// byte-identical. Buffers at most one response body in memory (only on the
// '{'-leading path); the common case never buffers.
func streamExport(rc io.ReadCloser, db int, sql string) error {
	defer rc.Close()
	br := bufio.NewReader(rc)
	peek, _ := br.Peek(1)
	if len(peek) == 0 || peek[0] != '{' {
		_, err := io.Copy(os.Stdout, br)
		return err
	}
	body, readErr := io.ReadAll(br)
	if qe := bodyQueryError(body, db, sql); qe != nil {
		return qe
	}
	if _, err := os.Stdout.Write(body); err != nil {
		return err
	}
	return readErr
}

func guessTableFromSQL(sql string) string {
	if m := reFromTable.FindStringSubmatch(sql); len(m) > 1 {
		return strings.ToLower(m[1])
	}
	return ""
}
