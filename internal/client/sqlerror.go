package client

import (
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
)

// MissingName is a column or table the database said it does not know.
type MissingName struct {
	Kind     string // "unknown_column" or "unknown_table"
	Name     string // as reported, with its qualifier: "o.total", "shop.orders"
	Clause   string // MySQL only: "where clause", "field list", ...
	Postgres bool   // the wording is Postgres', not MySQL's
}

var (
	reMyColumn = regexp.MustCompile(`Unknown column ['"]([^'"]+)['"](?: in ['"]([^'"]+)['"])?`)
	reMyTable  = regexp.MustCompile(`Table ['"]?([^'" ]+)['"]? doesn't exist`)
	rePgColumn = regexp.MustCompile(`column (?:"([^"]+)"|([^\s"]+)) does not exist`)
	rePgTable  = regexp.MustCompile(`relation "([^"]+)" does not exist`)
)

// ParseMissingName reads a MySQL/MariaDB or Postgres error message.
func ParseMissingName(msg string) (MissingName, bool) {
	if m := reMyColumn.FindStringSubmatch(msg); m != nil {
		return MissingName{Kind: "unknown_column", Name: m[1], Clause: m[2]}, true
	}
	if m := reMyTable.FindStringSubmatch(msg); m != nil {
		return MissingName{Kind: "unknown_table", Name: m[1]}, true
	}
	if m := rePgColumn.FindStringSubmatch(msg); m != nil {
		return MissingName{Kind: "unknown_column", Name: m[1] + m[2], Postgres: true}, true
	}
	if m := rePgTable.FindStringSubmatch(msg); m != nil {
		return MissingName{Kind: "unknown_table", Name: m[1], Postgres: true}, true
	}
	return MissingName{}, false
}

// Detail is the server's own message. Metabase wraps a failure in a large
// object with the driver's stack trace; from such a body only the message is
// kept. Any other body is returned as it is.
func (e *APIError) Detail() string {
	if !isTraceBody(e.Body) {
		return e.Body
	}
	for _, path := range []string{"error", "message", "cause", "via.0.error", "via.0.message"} {
		if v := gjson.Get(e.Body, path); v.Type == gjson.String && v.String() != "" {
			return v.String()
		}
	}
	return "the server sent a stack trace without a message (--verbose prints it)"
}

func isTraceBody(body string) bool {
	if !strings.HasPrefix(strings.TrimSpace(body), "{") || !gjson.Valid(body) {
		return false
	}
	for _, path := range []string{"stacktrace", "trace", "via"} {
		if gjson.Get(body, path).IsArray() {
			return true
		}
	}
	return false
}
