package commands

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/tidwall/gjson"
)

// newShopServer lists two databases and records the one each query went to.
func newShopServer(t *testing.T) (srv *httptest.Server, requests *int, queried *int64) {
	t.Helper()
	resetDBListCacheForTest()
	t.Cleanup(resetDBListCacheForTest)
	requests, queried = new(int), new(int64)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests++
		switch r.URL.Path {
		case "/api/database":
			_, _ = w.Write([]byte(`{"data":[{"id":11,"name":"Shop Replica","engine":"mysql"},{"id":12,"name":"Events","engine":"clickhouse"}]}`))
		case "/api/table":
			_, _ = w.Write([]byte(`[{"id":1,"name":"orders","db_id":11}]`))
		default:
			body, _ := io.ReadAll(r.Body)
			*queried = gjson.GetBytes(body, "database").Int()
			_, _ = w.Write([]byte(`{"row_count":0,"data":{"rows":[],"cols":[]}}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, requests, queried
}

// Without --database and without a configured default, nothing is sent: any
// guess could run the query on the wrong database.
func TestDefaultDatabase_NoneConfigured(t *testing.T) {
	writeTestConfig(t, "")
	srv, requests, _ := newShopServer(t)
	cardsCreateName, cardsCreateSQL = "x", "SELECT 1"
	defer func() { cardsCreateName, cardsCreateSQL = "", "" }()
	for _, value := range []string{"", "0"} {
		setFlags(t, srv.URL, value)
		for name, run := range map[string]struct {
			cmd  *cobra.Command
			args []string
		}{
			"query":        {queryCmd, []string{"SELECT 1"}},
			"schema":       {schemaCmd, []string{"orders"}},
			"playground":   {playgroundCmd, []string{"SELECT 1"}},
			"tables list":  {tablesListCmd, nil},
			"cards create": {cardsCreateCmd, nil},
		} {
			if name == "tables list" && value == "0" {
				continue // there 0 means every database
			}
			_, _, err := captureRun(t, func() error { return run.cmd.RunE(run.cmd, run.args) })
			assertValidationError(t, err)
			for _, want := range []string{"--database", "default_db", "config.toml", "MBX_DEFAULT_DB", "mbx databases list"} {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("%s: the message must name %s: %v", name, want, err)
				}
			}
		}
	}
	if *requests != 0 {
		t.Errorf("%d requests sent, want none", *requests)
	}
}

func TestDefaultDatabase_Sources(t *testing.T) {
	const alias = "[databases.shop]\nname = \"Shop Replica\"\n"
	project := "default_project = \"p\"\n%[projects.p]\ndefault_db = 21\n" + alias
	for _, tc := range []struct {
		name, config, env string
		want              int64
		wantErr           string
	}{
		{"an id", "default_db = 7\n", "", 7, ""},
		{"an id as text", "default_db = \"7\"\n", "", 7, ""},
		{"an alias", "default_db = \"shop\"\n" + alias, "", 11, ""},
		{"a live name", "default_db = \"shop replica\"\n", "", 11, ""},
		{"an unknown name", "default_db = \"gone\"\n", "", 0, "not found"},
		{"the project's wins", strings.Replace(project, "%", "default_db = 7\n", 1), "", 21, ""},
		{"the environment's wins over both", strings.Replace(project, "%", "default_db = 7\n", 1), "shop", 11, ""},
		{"a file that cannot be read", "default_db = \n", "", 0, "config.toml"},
		{"a value of another type", "default_db = [7]\n", "", 0, "config.toml: TOML error on line 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeTestConfig(t, tc.config)
			t.Setenv("MBX_DEFAULT_DB", tc.env)
			srv, _, queried := newShopServer(t)
			setFlags(t, srv.URL, "")
			_, stderr, err := captureRun(t, func() error { return queryCmd.RunE(queryCmd, []string{"SELECT 1"}) })
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || *queried != tc.want {
				t.Fatalf("queried %d, want %d (err %v)", *queried, tc.want, err)
			}
			if !strings.HasPrefix(stderr, "database: ") {
				t.Errorf("the default must be echoed: %q", stderr)
			}
		})
	}
}

// ClickHouse is known by its engine, whatever its id.
func TestSchema_ClickHouseByEngine(t *testing.T) {
	writeTestConfig(t, "")
	for database, refused := range map[string]bool{"12": true, "Events": true, "11": false} {
		srv, _, queried := newShopServer(t)
		setFlags(t, srv.URL, database)
		_, _, err := captureRun(t, func() error { return schemaCmd.RunE(schemaCmd, []string{"orders"}) })
		if refused {
			assertValidationError(t, err)
			if *queried != 0 || err == nil || !strings.Contains(err.Error(), "mbx tables list --database 12") {
				t.Errorf("%s: queried %d, err %v", database, *queried, err)
			}
		} else if err != nil || *queried != 11 {
			t.Errorf("%s: queried %d, err %v", database, *queried, err)
		}
	}
}

// Metabase reports a failed query inside an HTTP 202: not an empty table.
func TestSchema_FailureInTheBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"status":"failed","error":"access denied","data":{"rows":[],"cols":[]}}`))
	}))
	defer srv.Close()
	setFlags(t, srv.URL, "11")
	_, _, err := captureRun(t, func() error { return schemaCmd.RunE(schemaCmd, []string{"orders"}) })
	if err == nil || !strings.Contains(err.Error(), "access denied") {
		t.Errorf("err = %v", err)
	}
}
