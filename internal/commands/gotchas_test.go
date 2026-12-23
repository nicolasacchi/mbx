package commands

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/config"
)

// gotchasFixture has two entries for one table (order matters), one table
// curated on two databases (scoping matters), and one header note.
const gotchasFixture = `
[[gotchas]]
db = 2
table = "orders"
column = "status_text"
hint = "the real column is 'status'"

[[gotchas]]
db = 2
table = "orders"
column = "total"
hint = "no such column — sum the order lines"

[[gotchas]]
db = 2
table = "products"
column = "name"
hint = "mostly NULL — use 'title'"

[[gotchas]]
db = 4
table = "products"
column = "name"
hint = "translated on this database"

[[notes]]
db = 2
table = "orders"
note = "orders has no 'status_text' column on DB 2"
`

// captureStderr runs fn with os.Stderr redirected to a pipe and returns
// everything written to it. Local to this file — config_test.go's
// captureConfigStdout captures stdout, not stderr, and other test files in
// this package redirect os.Stderr inline rather than via a shared helper.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stderr = w
	fn()
	w.Close()
	os.Stderr = orig
	out, _ := io.ReadAll(r)
	return string(out)
}

// writePrivateFile writes a file into the mbx config directory. The caller
// must already have pointed XDG_CONFIG_HOME at a temp dir.
func writePrivateFile(t *testing.T, name, content string) string {
	t.Helper()
	path, err := config.FilePath(name)
	if err != nil {
		t.Fatalf("config.FilePath: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// useGotchas isolates the config directory, writes gotchas.toml there ("" =
// no file) and drops the once-per-process copy before and after the test.
func useGotchas(t *testing.T, content string) {
	t.Helper()
	isolateConfigEnv(t)
	if content != "" {
		writePrivateFile(t, gotchasFileName, content)
	}
	sharedGotchas = sync.OnceValue(loadGotchasOrWarn)
	t.Cleanup(func() { sharedGotchas = sync.OnceValue(loadGotchasOrWarn) })
}

// assertValidationError checks the typed error main.go maps to exit code 3.
func assertValidationError(t *testing.T, err error) {
	t.Helper()
	var ec interface{ ExitCode() int }
	if !errors.As(err, &ec) || ec.ExitCode() != 3 {
		t.Errorf("want a typed error with exit code 3, got %v (%T)", err, err)
	}
}

// TestLintSQLForGotchas_OrderAndFormat pins the warning line format and that
// warnings come out in file order, not in the order the SQL names columns.
func TestLintSQLForGotchas_OrderAndFormat(t *testing.T) {
	useGotchas(t, gotchasFixture)
	out := captureStderr(t, func() {
		lintSQLForGotchas(2, "SELECT TOTAL, o.status_text FROM Orders o")
	})
	want := "warning: orders.status_text — the real column is 'status'\n" +
		"warning: orders.total — no such column — sum the order lines\n"
	if out != want {
		t.Errorf("lint output =\n%s\nwant\n%s", out, want)
	}
}

// TestLintSQLForGotchas_ScopedToDB pins that the lint is per-DB.
func TestLintSQLForGotchas_ScopedToDB(t *testing.T) {
	useGotchas(t, gotchasFixture)
	for db, want := range map[int]string{
		2:  "warning: products.name — mostly NULL — use 'title'\n",
		4:  "warning: products.name — translated on this database\n",
		14: "",
	} {
		out := captureStderr(t, func() {
			lintSQLForGotchas(db, "SELECT name FROM products")
		})
		if out != want {
			t.Errorf("db=%d: lint output = %q, want %q", db, out, want)
		}
	}
}

// TestLintSQLForGotchas_WordBoundaryNotSubstring: "username" must not match an
// entry for "name".
func TestLintSQLForGotchas_WordBoundaryNotSubstring(t *testing.T) {
	useGotchas(t, gotchasFixture)
	cases := []struct {
		name string
		sql  string
		want bool // whether any warning fires
	}{
		{"username join", "SELECT p.id, u.username FROM products p JOIN users u ON u.id = p.user_id", false},
		{"name_length", "SELECT name_length FROM products", false},
		{"subtotal", "SELECT subtotal FROM orders", false},
		{"bare name", "SELECT name FROM products", true},
		{"qualified name", "SELECT p.name FROM products p", true},
		{"uppercase", "SELECT NAME FROM PRODUCTS", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := captureStderr(t, func() {
				lintSQLForGotchas(2, tc.sql)
			})
			if got := out != ""; got != tc.want {
				t.Errorf("lint(%q) fired=%v, want %v — output: %q", tc.sql, got, tc.want, out)
			}
		})
	}
}

// TestGotchaHint: The envelope hint is scoped to the db, ignores case and is ""
// for an unknown name.
func TestGotchaHint(t *testing.T) {
	useGotchas(t, gotchasFixture)
	cases := []struct {
		db            int
		table, column string
		want          string
	}{
		{2, "orders", "status_text", "the real column is 'status'"},
		{2, "ORDERS", "Status_Text", "the real column is 'status'"},
		{4, "products", "name", "translated on this database"},
		{4, "orders", "status_text", ""},
		{2, "orders", "nobody_curated_this", ""},
		{2, "nobody_curated_this", "name", ""},
	}
	for _, tc := range cases {
		if got := gotchaHint(tc.db, tc.table, tc.column); got != tc.want {
			t.Errorf("gotchaHint(%d, %q, %q) = %q, want %q", tc.db, tc.table, tc.column, got, tc.want)
		}
	}
}

// TestSchemaGotchas_JSONGolden pins `mbx schema --gotchas`'s JSON output: an
// array of {db, table, column, hint} objects in file order, filtered to one
// table's entries (case-insensitively) when a table arg is given.
func TestSchemaGotchas_JSONGolden(t *testing.T) {
	useGotchas(t, gotchasFixture)
	origJSON := jsonFlag
	jsonFlag = true
	defer func() { jsonFlag = origJSON }()

	const (
		statusText = `{"column":"status_text","db":2,"hint":"the real column is 'status'","table":"orders"}`
		total      = `{"column":"total","db":2,"hint":"no such column — sum the order lines","table":"orders"}`
		name2      = `{"column":"name","db":2,"hint":"mostly NULL — use 'title'","table":"products"}`
		name4      = `{"column":"name","db":4,"hint":"translated on this database","table":"products"}`
	)
	cases := []struct {
		args []string
		want string
	}{
		{nil, "[" + strings.Join([]string{statusText, total, name2, name4}, ",") + "]\n"},
		{[]string{"ORDERS"}, "[" + statusText + "," + total + "]\n"},
		{[]string{"products"}, "[" + name2 + "," + name4 + "]\n"},
		{[]string{"no_such_table"}, "[]\n"},
	}
	for _, tc := range cases {
		var stdout string
		stderr := captureStderr(t, func() {
			stdout = captureConfigStdout(t, func() {
				if err := runSchemaGotchas(tc.args); err != nil {
					t.Fatalf("runSchemaGotchas(%v): %v", tc.args, err)
				}
			})
		})
		if stdout != tc.want {
			t.Errorf("args=%v: got\n%s\nwant\n%s", tc.args, stdout, tc.want)
		}
		if stderr != "" {
			t.Errorf("args=%v: unexpected stderr %q", tc.args, stderr)
		}
	}
}

// TestGotchas_MissingFile pins that no file means no gotchas and no error,
// that query stays silent, and that `schema --gotchas` explains the setup.
func TestGotchas_MissingFile(t *testing.T) {
	useGotchas(t, "")
	if out := captureStderr(t, func() { lintSQLForGotchas(2, "SELECT name FROM products") }); out != "" {
		t.Errorf("lint must stay silent without a file, got %q", out)
	}

	path, err := config.FilePath(gotchasFileName)
	if err != nil {
		t.Fatal(err)
	}
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureConfigStdout(t, func() {
			if err := runSchemaGotchas(nil); err != nil {
				t.Errorf("runSchemaGotchas: %v", err)
			}
		})
	})
	if strings.TrimSpace(stdout) != "[]" {
		t.Errorf("stdout = %q, want an empty array", stdout)
	}
	if !strings.Contains(stderr, path) || !strings.Contains(stderr, gotchasExample) {
		t.Errorf("stderr must name %s and show an entry, got %q", path, stderr)
	}
}

// TestGotchas_MalformedFile pins the split contract: `schema --gotchas` fails
// with a validation error naming the file, everything else warns exactly once
// per process and carries on.
func TestGotchas_MalformedFile(t *testing.T) {
	cases := map[string]string{
		"syntax error":    "[[gotchas]\n",
		"misspelled list": strings.Replace(gotchasFixture, "[[gotchas]]", "[[gotcha]]", 1),
		"missing hint":    "[[gotchas]]\ndb = 2\ntable = \"orders\"\ncolumn = \"total\"\n",
		"missing note":    "[[notes]]\ndb = 2\ntable = \"orders\"\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			useGotchas(t, content)
			err := runSchemaGotchas(nil)
			assertValidationError(t, err)
			if err != nil && !strings.Contains(err.Error(), gotchasFileName) {
				t.Errorf("error must name the file, got %v", err)
			}

			out := captureStderr(t, func() {
				lintSQLForGotchas(2, "SELECT total FROM orders")
				gotchaHint(2, "orders", "total")
			})
			if strings.Count(out, "\n") != 1 || !strings.HasPrefix(out, "warning: ") || !strings.Contains(out, gotchasFileName) {
				t.Errorf("want exactly one warning line naming the file, got %q", out)
			}
		})
	}
}

// TestSchema_PrintsHeaderNote pins the [[notes]] entries: printed on stderr
// for the matching database and table only.
func TestSchema_PrintsHeaderNote(t *testing.T) {
	useGotchas(t, gotchasFixture)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"rows":[],"cols":[]}}`))
	}))
	defer srv.Close()
	origDB := databaseFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key" // restored by isolateConfigEnv
	defer func() { databaseFlag = origDB }()

	const note = "note: orders has no 'status_text' column on DB 2\n"
	cases := []struct {
		db, table string
		want      bool
	}{
		{"2", "orders", true},
		{"4", "orders", false},
		{"2", "products", false},
	}
	for _, tc := range cases {
		databaseFlag = tc.db
		stderr := captureStderr(t, func() {
			captureConfigStdout(t, func() {
				if err := schemaCmd.RunE(schemaCmd, []string{tc.table}); err != nil {
					t.Errorf("schema %s: %v", tc.table, err)
				}
			})
		})
		if got := strings.Contains(stderr, note); got != tc.want {
			t.Errorf("db=%s table=%s: note printed=%v, want %v (stderr %q)", tc.db, tc.table, got, tc.want, stderr)
		}
	}
}

// TestErrorEnvelope_CarriesGotchaHint pins the third surface end to end: an
// "Unknown column" body error picks up the hint from gotchas.toml.
func TestErrorEnvelope_CarriesGotchaHint(t *testing.T) {
	useGotchas(t, gotchasFixture)
	out := captureStderr(t, func() {
		emitErrorEnvelopeFromBody("Unknown column 'status_text' in 'field list'", "", nil, 2, "SELECT status_text FROM orders")
	})
	if got := gjson.Get(out, "error.hint").String(); !strings.Contains(got, "orders: the real column is 'status'") {
		t.Errorf("error.hint = %q, envelope %s", got, out)
	}
}
