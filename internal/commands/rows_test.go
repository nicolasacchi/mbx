package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// newRowServer has total rows and answers the way Metabase does: at most
// serverCap of them, with data.rows_truncated when that many came out. Only an
// older server also applies the constraints of the request.
func newRowServer(t *testing.T, total int, honorsConstraints, marksCut bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/csv") {
			_, _ = io.WriteString(w, "id,note\r\n")
			for i := range total {
				_, _ = fmt.Fprintf(w, "%d,\"a \"\"b\"\"\nc\"\r\n", i)
			}
			return
		}
		limit := 2000
		if n := int(gjson.GetBytes(body, "constraints.max-results").Int()); honorsConstraints && n > 0 {
			limit = min(limit, n)
		}
		rows := [][]int{}
		for i := range min(total, limit) {
			rows = append(rows, []int{i})
		}
		data := map[string]any{"cols": []any{map[string]any{"name": "id"}}, "rows": rows}
		if marksCut && len(rows) == limit {
			data["rows_truncated"] = limit
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"database_id": 2, "row_count": len(rows), "data": data})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func setRows(t *testing.T, value string) {
	t.Helper()
	f := queryCmd.Flags().Lookup("rows")
	raw, csv := queryRawFlag, queryCSVFlag
	if value != "" {
		if err := queryCmd.Flags().Set("rows", value); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = f.Value.Set("0")
		f.Changed = false
		queryRawFlag, queryCSVFlag = raw, csv
	})
}

// --rows N gives at most N rows whatever the server does, and every answer
// that is or may be cut says so; one that is certainly whole does not.
func TestQuery_Rows(t *testing.T) {
	cases := []struct {
		name            string
		rows            string
		agent           bool
		total           int
		honors, unmarks bool
		want            int
		source          string // "" = no mark
		cap             int
	}{
		{name: "the server ignores the limit", rows: "3", total: 100, want: 3, source: "client", cap: 3},
		{name: "the server applies the limit", rows: "3", total: 100, honors: true, want: 3, source: "client", cap: 3},
		{name: "exactly as many rows as asked", rows: "3", total: 3, want: 3},
		{name: "exactly as many, limit applied", rows: "3", total: 3, honors: true, want: 3},
		{name: "fewer rows", rows: "3", total: 2, want: 2},
		{name: "trimmed, and the server stopped too", rows: "3", total: 5000, want: 3, source: "client", cap: 3},
		{name: "above the server's limit", rows: "2500", total: 5000, want: 2000, source: "server", cap: 2000},
		{name: "above the server's limit, no mark sent", rows: "2500", total: 5000, unmarks: true, want: 2000, source: "server", cap: 2000},
		{name: "the server's own limit asked for", rows: "2000", total: 5000, want: 2000, source: "server", cap: 2000},
		{name: "one below it", rows: "1999", total: 5000, want: 1999, source: "client", cap: 1999},
		{name: "no limit", rows: "0", total: 5000, want: 2000, source: "server", cap: 2000},
		{name: "no limit, whole", rows: "0", total: 1999, want: 1999},
		{name: "no flag", total: 150, want: 150},
		{name: "agent default", agent: true, total: 150, want: 100, source: "client", cap: 100},
		{name: "agent, exactly the default", agent: true, total: 100, want: 100},
		{name: "agent, lifted", agent: true, rows: "0", total: 150, want: 150},
	}
	for _, tc := range cases {
		for _, raw := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, raw=%v", tc.name, raw), func(t *testing.T) {
				if tc.agent {
					t.Setenv("MBX_AGENT_MODE", "1")
				}
				srv := newRowServer(t, tc.total, tc.honors, !tc.unmarks)
				setFlags(t, srv.URL, "2")
				setRows(t, tc.rows)
				queryRawFlag = raw
				stdout, stderr, err := captureRun(t, func() error { return queryCmd.RunE(queryCmd, []string{"SELECT id FROM t"}) })
				if err != nil {
					t.Fatal(err)
				}
				if !gjson.Valid(stdout) {
					t.Fatalf("not JSON: %.200s", stdout)
				}
				path := "rows"
				if raw {
					path = "data.rows"
				}
				rows := gjson.Get(stdout, path).Array()
				if len(rows) != tc.want || rows[0].Get("0").Int() != 0 || rows[len(rows)-1].Get("0").Int() != int64(tc.want-1) {
					t.Fatalf("got %d rows, want the first %d", len(rows), tc.want)
				}
				if n := gjson.Get(stdout, "row_count").Int(); !raw && n != int64(tc.want) {
					t.Errorf("row_count = %d, want %d", n, tc.want)
				}
				cut := tc.source != ""
				if got := gjson.Get(stdout, "truncated").Bool(); got != cut {
					t.Errorf("truncated = %v, want %v", got, cut)
				}
				if got := gjson.Get(stdout, "row_cap_source").String(); got != tc.source {
					t.Errorf("row_cap_source = %q, want %q", got, tc.source)
				}
				if got := gjson.Get(stdout, "row_cap").Int(); got != int64(tc.cap) {
					t.Errorf("row_cap = %d, want %d", got, tc.cap)
				}
				// A trim is certain, the server's limit is not.
				reason := gjson.Get(stdout, "truncated_reason").String()
				if strings.Contains(reason, "may be") != (tc.source == "server") || (reason != "") != cut {
					t.Errorf("truncated_reason = %q", reason)
				}
				if cut != strings.Contains(stderr, "warning: ") {
					t.Errorf("stderr = %q", stderr)
				}
			})
		}
	}
}

func TestQuery_NegativeRowsIsRefused(t *testing.T) {
	setFlags(t, "http://localhost:9", "2")
	setRows(t, "-1")
	_, _, err := captureRun(t, func() error { return queryCmd.RunE(queryCmd, []string{"SELECT 1"}) })
	assertValidationError(t, err)
}

// --csv has no limit of its own, but an explicit --rows holds there too.
// Records are counted, not lines, and are passed on byte for byte.
func TestQueryCSV_Rows(t *testing.T) {
	const record0, record1 = "0,\"a \"\"b\"\"\nc\"\r\n", "1,\"a \"\"b\"\"\nc\"\r\n"
	for _, tc := range []struct {
		rows  string
		total int
		want  string
		cut   bool
	}{
		{"2", 5, "id,note\r\n" + record0 + record1, true},
		{"2", 2, "id,note\r\n" + record0 + record1, false},
		{"2", 1, "id,note\r\n" + record0, false},
		{"2", 0, "id,note\r\n", false},
	} {
		srv := newRowServer(t, tc.total, false, true)
		setFlags(t, srv.URL, "2")
		setRows(t, tc.rows)
		queryCSVFlag = true
		stdout, stderr, err := captureRun(t, func() error { return queryCmd.RunE(queryCmd, []string{"SELECT id FROM t"}) })
		if err != nil || stdout != tc.want {
			t.Errorf("total %d: got %q, err %v", tc.total, stdout, err)
		}
		if got := strings.Contains(stderr, "warning: "); got != tc.cut {
			t.Errorf("total %d: stderr = %q", tc.total, stderr)
		}
	}
	// Agent mode's default does not cut a file nobody asked to cut.
	t.Setenv("MBX_AGENT_MODE", "1")
	srv := newRowServer(t, 150, false, true)
	setFlags(t, srv.URL, "2")
	queryRowsFlag, queryCmd.Flags().Lookup("rows").Changed = 0, false
	queryCSVFlag = true
	stdout, _, _ := captureRun(t, func() error { return queryCmd.RunE(queryCmd, []string{"SELECT id FROM t"}) })
	if got := strings.Count(stdout, "\r\n"); got != 151 {
		t.Errorf("agent mode: %d records, want 151", got)
	}
}

func TestCardsExecute_MarksTheServerLimit(t *testing.T) {
	for total, cut := range map[int]bool{1999: false, 5000: true} {
		resetDBListCacheForTest()
		srv := newRowServer(t, total, false, true)
		setFlags(t, srv.URL, "")
		stdout, stderr, err := captureRun(t, func() error { return cardsExecuteCmd.RunE(cardsExecuteCmd, []string{"101"}) })
		if err != nil {
			t.Fatal(err)
		}
		if gjson.Get(stdout, "truncated").Bool() != cut {
			t.Errorf("total %d: truncated = %s", total, gjson.Get(stdout, "truncated"))
		}
		// query's flags do not exist here: the way out must be this command's.
		if cut && (!strings.Contains(stderr, "mbx cards export") || strings.Contains(stderr, "--csv")) {
			t.Errorf("stderr = %q", stderr)
		}
	}
}

func TestActivityRecent_LimitIsMarked(t *testing.T) {
	orig := activityLimitFlag
	defer func() { activityLimitFlag = orig }()
	activityLimitFlag = 3
	for total, cut := range map[int]bool{3: false, 100: true} {
		srv := newRowServer(t, total, false, true)
		setFlags(t, srv.URL, "4")
		stdout, _, err := captureRun(t, func() error { return activityRecentCmd.RunE(activityRecentCmd, nil) })
		if err != nil {
			t.Fatal(err)
		}
		if n := len(gjson.Get(stdout, "rows").Array()); n != 3 || gjson.Get(stdout, "truncated").Bool() != cut {
			t.Errorf("total %d: %d rows, truncated = %s", total, n, gjson.Get(stdout, "truncated"))
		}
	}
}
