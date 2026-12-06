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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/client"
)

// queryError is a query failure reported inside a 2xx response body. It is
// what the error envelope (envelope.go) renders with table/column/hint/db,
// and what maps a SQL mistake to the validation exit code.
//
// Kind is one of unknown_column, unknown_table, invalid_query, query_error —
// or unexpected_response when the 2xx body is not a query result at all (see
// checkQueryResponse).
type queryError struct {
	Kind    string
	Message string
	Table   string
	Column  string
	Hint    string
	DB      int
}

func (e *queryError) Error() string {
	if e.Kind == kindUnexpectedResponse {
		return e.Message // not a query failure: the message names what came back instead
	}
	return "query error: " + e.Message
}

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
	case reUnknownTable.MatchString(errMsg):
		// Only MySQL's "Table 'db.t' doesn't exist". A bare "doesn't exist"
		// is not enough: "Key 'idx_foo' doesn't exist in table 'ordini'" is
		// about an index, and the table it names is real.
		qe.Kind = "unknown_table"
		qe.Table = reUnknownTable.FindStringSubmatch(errMsg)[1]
	case errType == "invalid-query":
		qe.Kind = "invalid_query"
	default:
		qe.Kind = "query_error"
	}
	return qe
}

// bodyQueryError returns the failure carried in a 2xx query response body,
// or nil when it carries none. A failure is a non-empty "error" or
// "status":"failed" (Metabase reports a database whose connection cannot be
// opened that way). nil does NOT mean the query succeeded — the body may not
// be a query result at all; the JSON query paths go through
// checkQueryResponse for that. streamExport uses this directly, because an
// export body (CSV, a json-format export) legitimately is not one.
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

// kindUnexpectedResponse is the envelope kind for a 2xx response to a query
// endpoint whose body is not a query result.
const kindUnexpectedResponse = "unexpected_response"

// checkQueryResponse is the one definition of "this query succeeded", shared
// by runDataset and runCardQuery (and so by probeDBHealth). A 2xx status and
// the absence of a failure marker are not enough: an SSO or proxy login page
// (200, text/html), a {"message":"maintenance"} body, an empty object or a
// truncated JSON document carry no "error" either, and used to be rendered as
// an empty result with exit 0 — or, for the health probe, as a live database.
//
// So after the failure check the body must be valid JSON AND look like a
// result: data.rows is an array, or status is "completed". Anything else is a
// *queryError of kind unexpected_response (exit 1) whose message quotes the
// start of the body, since what came back is the only clue to what answered.
func checkQueryResponse(resp []byte, db int, sql, endpoint string) error {
	if qe := bodyQueryError(resp, db, sql); qe != nil {
		return qe
	}
	reason := ""
	switch {
	case len(bytes.TrimSpace(resp)) == 0:
		reason = "the body is empty"
	case !json.Valid(resp):
		reason = "the body is not valid JSON"
	case !gjson.GetBytes(resp, "data.rows").IsArray() && gjson.GetBytes(resp, "status").String() != "completed":
		reason = `the body has neither data.rows nor status "completed"`
	default:
		return nil
	}
	msg := fmt.Sprintf("unexpected response from %s: not a query result (%s)", endpoint, reason)
	if snippet := bodySnippet(resp); snippet != "" {
		msg += ": " + snippet
	}
	return &queryError{Kind: kindUnexpectedResponse, Message: msg, DB: db}
}

// bodySnippetMax bounds how much of an unexpected body is quoted in an error.
const bodySnippetMax = 120

// bodySnippet is the start of body on a single line, for an error message:
// runs of whitespace (newlines included) collapse to one space, control and
// invalid bytes are dropped, and it is cut at about bodySnippetMax bytes on a
// rune boundary, with "…" marking the cut.
func bodySnippet(body []byte) string {
	var b strings.Builder
	space := false
	for _, r := range string(body) { // ranges by rune; invalid bytes come out as U+FFFD
		switch {
		case unicode.IsSpace(r):
			space = b.Len() > 0
			continue
		case r == utf8.RuneError || unicode.IsControl(r):
			continue
		}
		need := utf8.RuneLen(r)
		if space {
			need++ // the single space standing in for the whitespace run
		}
		if b.Len()+need > bodySnippetMax {
			return b.String() + "…"
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(r)
	}
	return b.String()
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
	if err := checkQueryResponse(resp, db, sql, "POST /api/dataset"); err != nil {
		return nil, err
	}
	return resp, nil
}

// runCardQuery runs a saved question through POST /api/card/:id/query — the
// runDataset equivalent for cards. body is the parameters body from
// buildCardQueryBody ({} for the card's defaults). The SQL is not known here;
// the database id is taken from the response when Metabase includes it.
func runCardQuery(ctx context.Context, c *client.Client, cardID int, body map[string]any) ([]byte, error) {
	path := fmt.Sprintf("/api/card/%d/query", cardID)
	resp, err := c.PostQuery(ctx, path, body)
	if err != nil {
		return nil, err
	}
	if err := checkQueryResponse(resp, int(gjson.GetBytes(resp, "database_id").Int()), "", "POST "+path); err != nil {
		return nil, err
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
