package commands

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestActivityRecent_Database(t *testing.T) {
	const alias = "[databases.internal]\nname = \"App DB\"\n"
	cases := []struct {
		name     string
		config   string
		database string
		answer   string
		wantDB   int64
		wantErr  string
	}{
		{"no alias, no request", "", "", "", 0, "[databases.internal]"},
		{"configured alias", alias, "", `{"data":{"rows":[]}}`, 9, ""},
		{"--database wins", alias, "4", `{"data":{"rows":[]}}`, 4, ""},
		{"failure in the body", alias, "", `{"status":"failed","error":"relation \"query_execution\" does not exist"}`, 9, "query_execution"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetDBListCacheForTest()
			writeTestConfig(t, tc.config)
			var gotDB int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/database" {
					_, _ = w.Write([]byte(`{"data":[{"id":2,"name":"Shop Replica","engine":"mysql"},{"id":9,"name":"App DB","engine":"postgres"}]}`))
					return
				}
				body, _ := io.ReadAll(r.Body)
				gotDB = gjson.GetBytes(body, "database").Int()
				_, _ = w.Write([]byte(tc.answer))
			}))
			defer srv.Close()
			setFlags(t, srv.URL, tc.database)
			_, _, err := captureRun(t, func() error { return activityRecentCmd.RunE(activityRecentCmd, nil) })
			if gotDB != tc.wantDB {
				t.Errorf("queried database %d, want %d", gotDB, tc.wantDB)
			}
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}
