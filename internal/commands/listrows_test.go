package commands

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// newListServer answers every list with 150 rows that have a large extra field.
func newListServer(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rows := make([]string, 150)
		for i := range rows {
			rows[i] = fmt.Sprintf(`{"big":"%s","collection":{"id":7,"name":"Sales","slug":"sales"},"db_id":11,"id":%d,"name":"row <%d>"}`, strings.Repeat("x", 5000), i+1, i+1)
		}
		list := "[" + strings.Join(rows, ",") + "]"
		if r.URL.Path == "/api/dashboard" || r.URL.Path == "/api/collection" {
			list = `{"data":` + list + `}` // some versions wrap these
		}
		_, _ = io.WriteString(w, list)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestLists_ShortRowsAndCap(t *testing.T) {
	disablePrewarm = true
	url := newListServer(t)
	for _, group := range []string{"cards", "tables", "dashboards", "collections"} {
		for _, tt := range []struct {
			name  string
			agent bool
			args  []string
			rows  int // -1: the output is not a list
			out   string
			full  bool
			notes []string
		}{
			{"person", false, nil, 150, "", false, []string{"left out of the rows: big", "--full"}},
			{"agent", true, nil, 100, "", false, []string{"left out of the rows: big", "first 100 of 150 rows", "--rows 0"}},
			{"agent, all rows", true, []string{"--rows", "0"}, 150, "", false, []string{"left out"}},
			{"agent, two rows", true, []string{"--rows", "2"}, 2, "", false, []string{"first 2 of 150"}},
			{"agent, full", true, []string{"--full"}, 150, "", true, nil},
			{"agent, count", true, []string{"--jq", "#"}, -1, "150", false, nil},
			{"agent, search beyond the cap", true, []string{"--jq", `#(id==140).name`}, -1, `"row <140>"`, false, nil},
			{"agent, a field outside the short row", true, []string{"--jq", "#.big"}, 100, "", true, []string{"first 100 of 150"}},
			{"agent, a nested field outside the short row", true, []string{"--rows", "0", "--jq", `#(collection.slug=="sales")#|#`}, -1, "150", false, nil},
			{"agent, nested values", true, []string{"--rows", "2", "--jq", "#.collection.slug"}, -1, `["sales","sales"]`, false, []string{"first 2 of 150"}},
			{"agent, a nested object", true, []string{"--jq", "0.collection"}, -1, `{"id":7,"name":"Sales","slug":"sales"}`, false, nil},
			{"agent, a wildcard", true, []string{"--jq", "#.bi*|#"}, -1, "150", false, nil},
			{"agent, the field names", true, []string{"--jq", "0.@keys"}, -1, `["big","collection","db_id","id","name"]`, false, nil},
			{"agent, no such field", true, []string{"--jq", "0.nope"}, -1, "null", false, nil},
			{"agent, no such row", true, []string{"--jq", "#(id==0)#"}, -1, "[]", false, nil},
			{"agent, whole rows", true, []string{"--jq", `#(big%"x*")#`}, 100, "", false, []string{"left out of the rows: big", "first 100 of 150"}},
			{"agent, one whole row", true, []string{"--jq", "4"}, 1, "", false, []string{"left out of the rows: big"}},
		} {
			t.Run(group+" "+tt.name, func(t *testing.T) {
				listFullFlag, listRowsFlag, jqFlag = false, 0, ""
				t.Cleanup(func() {
					listFullFlag, listRowsFlag, jqFlag, urlFlag, apiKeyFlag, databaseFlag = false, 0, "", "", "", ""
				})
				if tt.agent {
					t.Setenv("CLAUDECODE", "1")
				}
				sub, _, err := rootCmd.Find([]string{group, "list"})
				if err != nil {
					t.Fatal(err)
				}
				if f := sub.Flags().Lookup("rows"); f != nil {
					f.Changed = false
				}
				rootCmd.SetArgs(append([]string{group, "list", "--url", url, "--api-key", "k", "--database", "11"}, tt.args...))
				stdout, stderr, err := captureRun(t, rootCmd.Execute)
				if err != nil {
					t.Fatal(err)
				}
				if tt.rows < 0 {
					if got := strings.TrimSpace(stdout); got != tt.out {
						t.Errorf("got %.200s, want %s", got, tt.out)
					}
				} else if got := gjson.Parse(stdout); !gjson.Valid(stdout) || len(got.Array()) != tt.rows {
					t.Errorf("%d rows, want %d", len(got.Array()), tt.rows)
				}
				if full := strings.Contains(stdout, "xxxx"); full != tt.full {
					t.Errorf("large field printed = %v, want %v", full, tt.full)
				}
				for _, note := range tt.notes {
					if !strings.Contains(stderr, note) {
						t.Errorf("stderr must contain %q: %s", note, stderr)
					}
				}
				if len(tt.notes) == 0 && strings.Contains(stderr, "warning") {
					t.Errorf("nothing was cut: %s", stderr)
				}
			})
		}
	}
}

// Short rows keep the server's values and their nesting.
func TestShortRows(t *testing.T) {
	in := `[{"z":1,"collection":{"id":7,"name":"Sales","slug":"s"},"id":12345678901234567890,"name":"a \u003c b"},{"id":2,"collection":null}]`
	got, omitted := shortRows([]byte(in), shortFields["cards.list"])
	want := `[{"id":12345678901234567890,"name":"a \u003c b","collection":{"id":7,"name":"Sales"}},{"id":2,"collection":null}]`
	if string(got) != want || strings.Join(omitted, ",") != "collection.slug,z" {
		t.Errorf("got %s, omitted %v", got, omitted)
	}
	for _, other := range []string{`{"error":"x"}`, `[1,2]`, `[]`, `null`} {
		if holdsWholeRows([]byte(other), []byte(other)) {
			t.Errorf("%s is not a list of rows", other)
		}
	}
}

func TestLists_NegativeRows(t *testing.T) {
	listRowsFlag = -1
	t.Cleanup(func() { listRowsFlag = 0 })
	assertValidationError(t, printList(cardsListCmd, "cards.list", []byte(`[]`)))
}
