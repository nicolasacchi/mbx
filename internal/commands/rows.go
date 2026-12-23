package commands

// Row limits. Two different ones can cut an answer: the number of rows the
// caller asked for, which mbx enforces itself, and Metabase's own limit on the
// rows it sends for display. Current Metabase ignores the limits in a request
// ("constraints"); older versions apply them. mbx therefore asks for one row
// more than wanted and trims: an extra row proves that there are more.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/tidwall/gjson"
)

// metabaseServerRowCap is Metabase's default limit for a query without
// aggregation (MB_UNAGGREGATED_QUERY_ROW_LIMIT). It is only used when the
// answer does not name the limit itself.
const metabaseServerRowCap = 2000

// rowLimit is what a command knows about the rows it wants. The two texts are
// the way out of each limit, in the command's own flags.
type rowLimit struct {
	rows     int // 0 = no limit
	more     string
	fromHost string
}

// rowCut describes an answer that is cut, or may be.
type rowCut struct {
	Truncated bool   `json:"truncated"`
	RowCap    int    `json:"row_cap"`
	Source    string `json:"row_cap_source"` // "client" or "server"
	Reason    string `json:"truncated_reason"`
}

// constraints is the request's part of the limit; nil without one.
func (l rowLimit) constraints() map[string]any {
	if l.rows <= 0 {
		return nil
	}
	return map[string]any{"max-results": l.rows + 1, "max-results-bare-rows": l.rows + 1}
}

// serverRowLimit returns the limit at which the server stopped, 0 when the
// answer has fewer rows. Exactly as many rows as the limit does not prove that
// something is missing, only that it may be.
func serverRowLimit(resp []byte, shown int) int {
	if v := gjson.GetBytes(resp, "data.rows_truncated"); v.Type == gjson.Number && v.Int() > 0 {
		return int(v.Int())
	}
	if shown == metabaseServerRowCap {
		return metabaseServerRowCap
	}
	return 0
}

// apply trims data.rows of a query answer to the limit, and says on stderr and
// in the returned rowCut when rows are or may be missing. nil = whole.
func (l rowLimit) apply(resp []byte) ([]byte, *rowCut) {
	rows := gjson.GetBytes(resp, "data.rows")
	all := rows.Array()
	if l.rows > 0 && len(all) > l.rows {
		var b bytes.Buffer
		b.Write(resp[:rows.Index])
		for i, row := range all[:l.rows] {
			b.WriteByte("[,"[min(i, 1)])
			b.WriteString(row.Raw)
		}
		b.WriteByte(']')
		b.Write(resp[rows.Index+len(rows.Raw):])
		return b.Bytes(), l.trimmed()
	}
	if limit := serverRowLimit(resp, len(all)); limit > 0 {
		cut := &rowCut{true, limit, "server", fmt.Sprintf("Metabase stops at %d rows: there may be more", limit)}
		warnCut(cut, l.fromHost)
		return resp, cut
	}
	return resp, nil
}

func (l rowLimit) trimmed() *rowCut {
	cut := &rowCut{true, l.rows, "client", fmt.Sprintf("only the first %d rows are shown: there are more", l.rows)}
	warnCut(cut, l.more)
	return cut
}

func warnCut(cut *rowCut, wayOut string) {
	fmt.Fprintf(os.Stderr, "warning: %s; %s\n", cut.Reason, wayOut)
}

// markRaw puts the fields of cut in front of a raw answer, whose own fields
// (row_count included) stay as the server sent them.
func markRaw(resp []byte, cut *rowCut) []byte {
	resp = bytes.TrimSpace(resp)
	if cut == nil || len(resp) == 0 || resp[0] != '{' {
		return resp
	}
	mark, err := json.Marshal(cut)
	if err != nil {
		return resp
	}
	mark[len(mark)-1] = ','
	return append(mark, resp[1:]...)
}

// csvLimiter passes on the header and the first records of a CSV export byte
// for byte. A line break inside quotes does not end a record.
type csvLimiter struct {
	r      io.Reader
	left   int // records still to pass on, header included
	quoted bool
	more   bool // something came after the last one
}

func (l *csvLimiter) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	for i, c := range p[:n] {
		if l.left == 0 {
			l.more = true
			return i, io.EOF
		}
		if c == '"' {
			l.quoted = !l.quoted
		} else if c == '\n' && !l.quoted {
			l.left--
		}
	}
	return n, err
}
