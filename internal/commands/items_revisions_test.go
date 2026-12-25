package commands

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Each verb asks the path that Metabase documents. A wrong id asks nothing.
func TestDashboardRevisionsAndCollectionItems_Paths(t *testing.T) {
	disablePrewarm = true
	for _, tt := range []struct {
		name string
		args []string
		want string // "" when the argument is refused
	}{
		{"dashboard revisions", []string{"dashboards", "revisions", "12"}, "/api/revision?entity=dashboard&id=12"},
		{"items of a collection", []string{"collections", "items", "7"}, "/api/collection/7/items"},
		{"items of the top level", []string{"collections", "items", "root"}, "/api/collection/root/items"},
		{"another word", []string{"collections", "items", "roots"}, ""},
		{"a path", []string{"collections", "items", "root/../7"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var asked []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked = append(asked, r.URL.RequestURI())
				_, _ = io.WriteString(w, `[]`)
			}))
			t.Cleanup(srv.Close)
			t.Cleanup(func() { urlFlag, apiKeyFlag, databaseFlag = "", "", "" })
			rootCmd.SetArgs(append(tt.args, "--url", srv.URL, "--api-key", "k", "--database", "11"))
			_, _, err := captureRun(t, rootCmd.Execute)
			if tt.want == "" {
				assertValidationError(t, err)
				if len(asked) != 0 {
					t.Errorf("asked %v", asked)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(asked) != 1 || asked[0] != tt.want {
				t.Errorf("asked %v, want %s", asked, tt.want)
			}
		})
	}
}
