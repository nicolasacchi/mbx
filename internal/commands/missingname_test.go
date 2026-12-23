package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/client"
)

// captureRun runs f with stdout and stderr redirected.
func captureRun(t *testing.T, f func() error) (stdout, stderr string, err error) {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	rOut, wOut, _ := os.Pipe()
	rErr, wErr, _ := os.Pipe()
	os.Stdout, os.Stderr = wOut, wErr
	outCh, errCh := make(chan string), make(chan string)
	read := func(r io.Reader, ch chan string) { b, _ := io.ReadAll(r); ch <- string(b) }
	go read(rOut, outCh)
	go read(rErr, errCh)
	defer func() { os.Stdout, os.Stderr = origOut, origErr }()
	err = f()
	_ = wOut.Close()
	_ = wErr.Close()
	return <-outCh, <-errCh, err
}

// setFlags points the global flags at a test server for one test.
func setFlags(t *testing.T, url, database string) {
	t.Helper()
	u, k, d, v, to := urlFlag, apiKeyFlag, databaseFlag, verboseFlag, timeoutFlag
	urlFlag, apiKeyFlag, databaseFlag = url, "test-key", database
	t.Cleanup(func() { urlFlag, apiKeyFlag, databaseFlag, verboseFlag, timeoutFlag = u, k, d, v, to })
}

func envelopeOf(t *testing.T, stderr string) gjson.Result {
	t.Helper()
	for _, line := range strings.Split(stderr, "\n") {
		if strings.HasPrefix(line, `{"error"`) {
			return gjson.Get(line, "error")
		}
	}
	t.Fatalf("no error envelope on stderr: %q", stderr)
	return gjson.Result{}
}

var schemaFixture = map[string][]string{
	"orders":   {"id", "state", "created_at", "customer_id"},
	"products": {"id", "name", "price", "maker_id"},
	"lines":    {"id", "order_id", "product_id", "quantity"},
}

var reLookup = regexp.MustCompile(`SELECT (\d+) AS i.*?TABLE_NAME\)? = '([^']+)'`)

// traceBody is the shape of a current Metabase's HTTP 400 for a bad query.
func traceBody(message string) string {
	b, _ := json.Marshal(map[string]any{
		"database_id": 2, "status": "failed", "class": "class java.sql.SQLException",
		"via":        []any{map[string]any{"class": "driver.SqlException", "error": message, "stacktrace": []string{"driver.SqlException.of(SqlException.java:13)"}}},
		"error_type": "invalid-query", "error": message,
		"stacktrace": []string{"driver.Protocol.read(Protocol.java:9)"},
	})
	return string(b)
}

// newSchemaServer fails every query with message and answers the lookups on
// INFORMATION_SCHEMA from schemaFixture.
func newSchemaServer(t *testing.T, message string) (*httptest.Server, *int) {
	t.Helper()
	metadataCache = map[string][]gjson.Result{}
	lookups := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sql := gjson.GetBytes(body, "native.query").String()
		if !strings.Contains(sql, "INFORMATION_SCHEMA") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(traceBody(message)))
			return
		}
		lookups++
		rows := [][]any{}
		if strings.Contains(sql, "INFORMATION_SCHEMA.TABLES") {
			for _, name := range []string{"lines", "orders", "products"} {
				rows = append(rows, []any{name})
			}
		}
		for _, m := range reLookup.FindAllStringSubmatch(sql, -1) {
			for p, c := range schemaFixture[m[2]] {
				rows = append(rows, []any{json.Number(m[1]), p + 1, "shop", m[2], c})
			}
		}
		out, _ := json.Marshal(map[string]any{"status": "completed", "data": map[string]any{"rows": rows}})
		_, _ = w.Write(out)
	}))
	t.Cleanup(srv.Close)
	return srv, &lookups
}

func TestQuery_UnknownNameIsExplained(t *testing.T) {
	const pg = "ERROR: "
	cases := []struct {
		name    string
		message string
		sql     string
		table   string
		want    []string
		reject  []string
	}{
		{"one table", "Unknown column 'stat' in 'field list'", "SELECT stat FROM orders",
			"orders", []string{"stat was looked for in orders", "similar columns that exist: state", "columns of orders: id, state, created_at, customer_id"}, nil},
		{"alias", "Unknown column 'p.nme' in 'where clause'", "SELECT o.id FROM orders o JOIN lines l ON l.order_id=o.id JOIN products AS p ON p.id=l.product_id WHERE p.nme = 'x -- y'",
			"products", []string{"products (p)", "similar columns that exist: name"}, []string{"columns of orders"}},
		{"column of a joined table", "Unknown column 'o.price' in 'field list'", "SELECT o.price FROM orders o, products p",
			"orders", []string{"looked for in orders (o)", "products (p) has a column price"}, nil},
		{"bare name in a join", "Unknown column 'pric' in 'field list'", "SELECT pric FROM orders o JOIN products p ON p.id=o.id",
			"", []string{"looked for in orders (o), products (p)", "similar columns that exist: products.price"}, nil},
		{"subquery in WHERE", "Unknown column 'quantty' in 'where clause'", "SELECT id FROM products WHERE EXISTS (SELECT 1 FROM lines WHERE quantty > 1)",
			"", []string{"looked for in lines, products", "lines.quantity"}, nil},
		{"derived table inside", "Unknown column 'stat' in 'field list'", "SELECT t.stat FROM (SELECT stat FROM orders) t JOIN products p ON 1=1",
			"orders", []string{"looked for in orders;"}, []string{"products"}},
		{"derived table outside", "Unknown column 't.price' in 'field list'", "SELECT t.price FROM (SELECT id FROM products) t",
			"", []string{"looked for in the subquery t"}, []string{"products", "similar"}},
		{"CTE", "Unknown column 'c.state' in 'field list'", "WITH orders AS (SELECT id FROM orders) SELECT c.state FROM orders c",
			"", []string{"the WITH query orders"}, []string{"columns of", "similar"}},
		{"inside a CTE", "Unknown column 'stat' in 'field list'", "WITH a AS (SELECT stat FROM orders), b AS (SELECT id FROM products) SELECT * FROM a, b",
			"orders", []string{"similar columns that exist: state"}, []string{"products"}},
		{"the schema clears the other use", "Unknown column 'state' in 'where clause'", "SELECT state FROM orders WHERE id IN (SELECT id FROM products) UNION SELECT name FROM products WHERE state = 1",
			"products", []string{"looked for in products"}, []string{"looked for in orders"}},
		{"alias hides the table name", "Unknown column 'orders.id' in 'field list'", "SELECT orders.id FROM orders o",
			"", []string{"orders has the alias o there: write o instead of orders"}, []string{"looked for"}},
		{"unknown qualifier", "Unknown column 'x.id' in 'field list'", "SELECT x.id FROM orders o",
			"", []string{"no table or alias named x"}, []string{"similar"}},
		{"output alias in WHERE", "Unknown column 'who' in 'where clause'", "SELECT customer_id AS who FROM orders WHERE who = 1",
			"orders", []string{"who is an output alias of the same SELECT and cannot be used in the where clause"}, nil},
		{"implicit output alias", "Unknown column 'who' in 'where clause'", "SELECT customer_id who FROM orders WHERE who = 1",
			"orders", []string{"who is an output alias"}, nil},
		{"exists but out of reach", "Unknown column 'orders.id' in 'on clause'", "SELECT 1 FROM orders, products JOIN lines ON lines.id = orders.id",
			"", []string{"orders has a column id, but orders.id is not visible"}, []string{"similar", "looked for"}},
		{"ON sees only earlier tables", "Unknown column 'nme' in 'on clause'", "SELECT 1 FROM orders JOIN lines ON nme = 1 JOIN products ON 1=1",
			"", []string{"looked for in orders, lines"}, []string{"products"}},
		{"USING blames the side without it", "Unknown column 'price' in 'from clause'", "SELECT price FROM products JOIN lines USING (price)",
			"lines", []string{"looked for in lines"}, []string{"looked for in products"}},
		{"ORDER BY of a UNION", "Unknown column 'stat' in 'order clause'", "SELECT id FROM orders UNION SELECT id FROM products ORDER BY stat",
			"", nil, []string{"looked", "similar"}},
		{"FROM inside a function", "Unknown column 'stat' in 'field list'", "SELECT EXTRACT(DAY FROM created_at), TRIM(LEADING 'a' FROM stat) FROM `orders`",
			"orders", []string{"similar columns that exist: state"}, nil},
		{"not a SELECT", "Unknown column 'stat' in 'where clause'", "DELETE FROM orders WHERE stat = 1",
			"", nil, []string{"looked", "similar"}},
		{"executable comment", "Unknown column 'stat' in 'field list'", "SELECT stat FROM orders /*! JOIN products */",
			"", nil, []string{"looked", "similar"}},
		{"table without metadata", "Unknown column 'stat' in 'field list'", "SELECT stat FROM hidden",
			"hidden", []string{"stat was looked for in hidden"}, []string{"similar", "columns of"}},
		{"Postgres", pg + "column o.stat does not exist\n  Position: 8", `SELECT o.stat FROM "orders" o WHERE id::text = 'a'`,
			"orders", []string{"similar columns that exist: state"}, nil},
		{"Postgres, bare", pg + `column "stat" does not exist`, "SELECT stat FROM Orders WHERE name IS NOT DISTINCT FROM 'x'",
			"Orders", []string{"similar columns that exist: state"}, nil},
		{"unknown table", "Table 'shop.order' doesn't exist", "SELECT * FROM `order`",
			"shop.order", []string{"similar tables that exist: orders"}, nil},
		{"unknown table, WITH name", "Table 'shop.recnt' doesn't exist", "WITH recent AS (SELECT 1) SELECT * FROM recnt",
			"shop.recnt", []string{"similar WITH names in the query: recent"}, []string{"similar tables"}},
		{"unknown table, Postgres", pg + `relation "order" does not exist`, `SELECT * FROM "order"`,
			"order", []string{"similar tables that exist: orders"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newSchemaServer(t, tc.message)
			setFlags(t, srv.URL, "7")
			_, stderr, err := captureRun(t, func() error { return queryCmd.RunE(queryCmd, []string{tc.sql}) })
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("the database's own message must survive, got %v", err)
			}
			var ec interface{ ExitCode() int }
			if !errors.As(err, &ec) || ec.ExitCode() != 3 {
				t.Errorf("exit code changed for %v", err)
			}
			if strings.Contains(stderr+err.Error(), ".java") {
				t.Errorf("stack trace printed: %s", stderr)
			}
			env := envelopeOf(t, stderr)
			if got := env.Get("table").String(); got != tc.table {
				t.Errorf("table = %q, want %q", got, tc.table)
			}
			if env.Get("db").Int() != 7 || env.Get("message").String() == "" {
				t.Errorf("envelope lost a field: %s", env.Raw)
			}
			hint := env.Get("hint").String() + ";"
			for _, want := range tc.want {
				if !strings.Contains(hint, want) {
					t.Errorf("hint lacks %q: %s", want, hint)
				}
			}
			for _, reject := range tc.reject {
				if strings.Contains(hint, reject) {
					t.Errorf("hint must not say %q: %s", reject, hint)
				}
			}
		})
	}
}

func TestQuery_VerbosePrintsTheStackTrace(t *testing.T) {
	srv, _ := newSchemaServer(t, "Unknown column 'stat' in 'field list'")
	setFlags(t, srv.URL, "7")
	verboseFlag = true
	_, stderr, _ := captureRun(t, func() error { return queryCmd.RunE(queryCmd, []string{"SELECT stat FROM orders"}) })
	if !strings.Contains(stderr, "Protocol.java:9") {
		t.Errorf("--verbose must print the full error body: %s", stderr)
	}
}

// A list the server cut proves nothing about the names that are not in it.
func TestQuery_CutTableListIsNotUsed(t *testing.T) {
	metadataCache = map[string][]gjson.Result{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "INFORMATION_SCHEMA") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(traceBody("Table 'shop.zebra' doesn't exist")))
			return
		}
		rows := [][]string{}
		for i := range 2000 {
			rows = append(rows, []string{fmt.Sprintf("t%d", i)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"rows": rows, "rows_truncated": 2000}})
	}))
	defer srv.Close()
	setFlags(t, srv.URL, "7")
	_, stderr, _ := captureRun(t, func() error { return queryCmd.RunE(queryCmd, []string{"SELECT 1 FROM zebra"}) })
	if hint := envelopeOf(t, stderr).Get("hint").String(); strings.Contains(hint, "none of the") {
		t.Errorf("hint = %q", hint)
	}
}

func TestMetadata_CachedPerProcess(t *testing.T) {
	srv, lookups := newSchemaServer(t, "Unknown column 'stat' in 'field list'")
	setFlags(t, srv.URL, "7")
	for range 2 {
		_, _, _ = captureRun(t, func() error { return queryCmd.RunE(queryCmd, []string{"SELECT stat FROM orders"}) })
	}
	if *lookups != 1 {
		t.Errorf("lookups = %d, want 1", *lookups)
	}
}

// A lookup that hangs must neither hide the error nor hold it back for long.
func TestQuery_SlowLookupKeepsTheError(t *testing.T) {
	metadataCache = map[string][]gjson.Result{}
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "INFORMATION_SCHEMA") {
			<-release
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(traceBody("Unknown column 'stat' in 'field list'")))
	}))
	defer func() { close(release); srv.Close() }()
	setFlags(t, srv.URL, "7")
	start := time.Now()
	_, stderr, err := captureRun(t, func() error { return queryCmd.RunE(queryCmd, []string{"SELECT stat FROM orders"}) })
	if took := time.Since(start); took > metadataLookupTimeout+2*time.Second {
		t.Errorf("the lookup held the error for %s", took)
	}
	env := envelopeOf(t, stderr)
	if err == nil || env.Get("kind").String() != "unknown_column" || env.Get("table").String() != "orders" {
		t.Errorf("err=%v envelope=%s", err, env.Raw)
	}
}

func TestQuery_CuratedHintNeedsTheRightTable(t *testing.T) {
	useGotchas(t, "[[gotchas]]\ndb = 7\ntable = \"orders\"\ncolumn = \"total\"\nhint = \"sum the lines\"\n")
	for sql, want := range map[string]bool{
		"SELECT total FROM orders":                          true,
		"SELECT p.total FROM orders o JOIN products p ON 1": false,
	} {
		name := "total"
		if !want {
			name = "p.total"
		}
		srv, _ := newSchemaServer(t, fmt.Sprintf("Unknown column '%s' in 'field list'", name))
		setFlags(t, srv.URL, "7")
		_, stderr, _ := captureRun(t, func() error { return queryCmd.RunE(queryCmd, []string{sql}) })
		if got := strings.Contains(envelopeOf(t, stderr).Get("hint").String(), "sum the lines"); got != want {
			t.Errorf("%s: curated hint = %v, want %v", sql, got, want)
		}
	}
}

func TestQuery_TimeoutSaysWhatToDo(t *testing.T) {
	for _, csv := range []bool{false, true} {
		release := make(chan struct{})
		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			if csv { // the answer starts, then stalls
				_, _ = w.Write([]byte("id\n1\n"))
				w.(http.Flusher).Flush()
			}
			<-release
		}))
		setFlags(t, srv.URL, "7")
		timeoutFlag = "200ms"
		queryCSVFlag = csv
		_, stderr, err := captureRun(t, func() error { return queryCmd.RunE(queryCmd, []string{"SELECT 1"}) })
		queryCSVFlag = false
		close(release)
		srv.Close()
		if err == nil {
			t.Fatalf("csv=%v: expected an error", csv)
		}
		env := envelopeOf(t, stderr)
		if env.Get("kind").String() != "timeout" {
			t.Errorf("csv=%v: kind = %s", csv, env.Raw)
		}
		for _, want := range []string{"200ms", "not retried", "narrow the query or raise --timeout"} {
			if !strings.Contains(err.Error(), want) || !strings.Contains(env.Get("message").String(), want) {
				t.Errorf("csv=%v: %q missing from %v", csv, want, err)
			}
		}
		if hits != 1 {
			t.Errorf("csv=%v: %d requests, want 1", csv, hits)
		}
	}
}

func TestQuery_EchoesOnlyAnImplicitDatabase(t *testing.T) {
	writeTestConfig(t, "default_db = 2\n"+prodConfig)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/database" {
			_, _ = w.Write([]byte(`{"data":[{"id":2,"name":"Shop Replica","engine":"mysql"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"row_count":1,"database_id":2,"data":{"cols":[{"name":"n"}],"rows":[[1]]}}`))
	}))
	defer srv.Close()
	for _, tc := range []struct {
		database string
		verbose  bool
		want     string
	}{
		{"", false, "database: 2\n"},
		{"0", false, "database: 2\n"},
		{"2", false, ""},
		{"prod", false, ""},
		{"Shop Replica", false, ""},
		{"prod", true, "database: 2 (Shop Replica)\n"},
	} {
		resetDBListCacheForTest()
		setFlags(t, srv.URL, tc.database)
		verboseFlag = tc.verbose
		_, stderr, err := captureRun(t, func() error { return queryCmd.RunE(queryCmd, []string{"SELECT 1 AS n"}) })
		if err != nil {
			t.Fatal(err)
		}
		if tc.verbose && strings.Contains(stderr, tc.want) {
			continue
		}
		if stderr != tc.want {
			t.Errorf("--database %q: stderr = %q, want %q", tc.database, stderr, tc.want)
		}
	}
}

func TestSimilarNames(t *testing.T) {
	names := []string{"id", "state", "created_at", "total_paid", "t.statr"}
	for want, first := range map[string]string{"stat": "state", "craeted_at": "created_at", "total": "total_paid", "zzz": "", "status_code": ""} {
		got := similarNames(want, names)
		if first == "" && len(got) > 0 || first != "" && (len(got) == 0 || got[0] != first) {
			t.Errorf("similarNames(%q) = %v, want first %q", want, got, first)
		}
	}
}

// Whatever the text, reading it must not panic: that would hide the error.
func FuzzFindMissingColumn(f *testing.F) {
	for _, sql := range []string{
		"WITH RECURSIVE a(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM a) SELECT o.x y FROM ((SELECT 1) t JOIN a AS o(z) USING (x)) ORDER BY x;",
		"EXPLAIN SELECT x FROM (VALUES (1)) v, LATERAL f(x) g, s.t PARTITION (p) q FORCE INDEX (i), ONLY z WHERE ((SELECT 1) + x) IS NOT DISTINCT FROM `a``b`",
		"SELECT 'a\\'b', \"c\", E'x' -- c\n FROM t # d", "WITH a AS", "SELECT x FROM", "(((", "SELECT x FROM t AS", "SELECT x FROM (",
	} {
		f.Add(sql)
	}
	f.Fuzz(func(t *testing.T, sql string) {
		for _, name := range []string{"Unknown column 'x' in 'from clause'", "Unknown column 'o.x' in 'field list'", `column "x" does not exist`, "Table 's.x' doesn't exist"} {
			env := errorEnvelope{DB: 1}
			missing, _ := client.ParseMissingName(name)
			explainMissing(&env, missing, nil, sql)
		}
	})
}
