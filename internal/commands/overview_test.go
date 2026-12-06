package commands

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/aliases"
	"github.com/nicolasacchi/mbx/internal/client"
)

// TestOverview_PerDatabaseHealth pins W8: `overview` probes every database
// with a cheap SELECT 1 and reports OK/FAIL per database, distinguishing a
// genuinely dead database from "no data" (a database that stays down for
// days is otherwise indistinguishable from an empty result).
func TestOverview_PerDatabaseHealth(t *testing.T) {
	isolateConfigEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/database":
			_, _ = w.Write([]byte(`{"data":[
				{"id":2,"name":"Example Replica","engine":"mysql"},
				{"id":35,"name":"Clickhouse Analytics","engine":"clickhouse"}
			]}`))
		case r.URL.Path == "/api/user/current":
			_, _ = w.Write([]byte(`{"id":1,"email":"x@example.com","common_name":"X","is_superuser":true}`))
		case r.URL.Path == "/api/dataset":
			var body struct {
				Database int `json:"database"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Database == 35 {
				// Fast, non-retryable failure — simulates the dead DB
				// without paying client.go's retry/backoff tax.
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"message":"database unreachable"}`))
				return
			}
			_, _ = w.Write([]byte(`{"row_count":1,"running_time":1,"database_id":2,"data":{"cols":[{"name":"1"}],"rows":[[1]]}}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	origURL, origKey, origJSON := urlFlag, apiKeyFlag, jsonFlag
	urlFlag, apiKeyFlag, jsonFlag = srv.URL, "test-key", true
	defer func() { urlFlag, apiKeyFlag, jsonFlag = origURL, origKey, origJSON }()

	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w

	runErr := overviewCmd.RunE(overviewCmd, nil)

	w.Close()
	os.Stdout = origStdout
	out, _ := io.ReadAll(r)

	if runErr != nil {
		t.Fatalf("RunE: %v", runErr)
	}

	health := gjson.GetBytes(out, "database_health")
	if !health.IsArray() {
		t.Fatalf("expected database_health array, got: %s", out)
	}
	byID := map[int64]gjson.Result{}
	health.ForEach(func(_, v gjson.Result) bool {
		byID[v.Get("id").Int()] = v
		return true
	})

	prod, ok := byID[2]
	if !ok {
		t.Fatalf("expected an entry for database 2, got: %s", out)
	}
	if !prod.Get("ok").Bool() {
		t.Errorf("expected database 2 to be healthy: %s", prod.Raw)
	}
	if prod.Get("kind").Exists() {
		t.Errorf("a healthy database must not carry a kind: %s", prod.Raw)
	}

	ch, ok := byID[35]
	if !ok {
		t.Fatalf("expected an entry for database 35, got: %s", out)
	}
	if ch.Get("ok").Bool() {
		t.Errorf("expected database 35 to be unhealthy: %s", ch.Raw)
	}
	if ch.Get("kind").String() != "database_unreachable" {
		t.Errorf("expected kind=database_unreachable, got: %s", ch.Raw)
	}
	if ch.Get("error").String() == "" {
		t.Errorf("expected a non-empty error message, got: %s", ch.Raw)
	}
}

// TestProbeDBHealth_InBodyFailure pins the false-OK fix: Metabase reports an
// unreachable database as HTTP 202 carrying status=failed / error, which the
// probe must treat as unhealthy.
func TestProbeDBHealth_InBodyFailure(t *testing.T) {
	isolateConfigEnv(t)
	cases := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"error field", `{"status":"failed","error":"Failed to create connection","data":{"rows":[],"cols":[]}}`, true},
		{"status only", `{"status":"failed","data":{"rows":[],"cols":[]}}`, true},
		{"healthy", `{"status":"completed","row_count":1,"data":{"cols":[{"name":"1"}],"rows":[[1]]}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := client.New(srv.URL, "k", "", false, 5*time.Second)
			got := probeDBHealth(c, 166)
			if (got != nil) != tc.wantErr {
				t.Fatalf("probeDBHealth err=%v, wantErr=%v", got, tc.wantErr)
			}
		})
	}
}

// TestOverview_ExitCode pins that `overview` no longer exits 0 when the
// snapshot itself is unusable: a failed auth check or database listing is
// returned as an error (typed, so the exit code is the canonical one) AFTER
// the JSON object is printed. One unreachable database stays exit 0.
func TestOverview_ExitCode(t *testing.T) {
	cases := []struct {
		name       string
		authStatus int
		dbStatus   int
		deadDB     bool
		wantExit   int // 0 = no error
		wantErrSub string
	}{
		{name: "healthy", authStatus: 200, dbStatus: 200},
		{name: "one database unreachable", authStatus: 200, dbStatus: 200, deadDB: true},
		{name: "auth fails", authStatus: 401, dbStatus: 200, wantExit: 2, wantErrSub: "auth check failed"},
		{name: "database listing fails", authStatus: 200, dbStatus: 403, wantExit: 2, wantErrSub: "database listing failed"},
		{name: "everything fails", authStatus: 401, dbStatus: 401, wantExit: 2, wantErrSub: "auth check failed"},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/user/current":
				w.WriteHeader(tc.authStatus)
				_, _ = w.Write([]byte(`{"id":1,"email":"x@example.com"}`))
			case "/api/database":
				w.WriteHeader(tc.dbStatus)
				_, _ = w.Write([]byte(`{"data":[{"id":2,"name":"Example Replica","engine":"mysql"}]}`))
			case "/api/dataset":
				w.WriteHeader(http.StatusAccepted)
				if tc.deadDB {
					_, _ = w.Write([]byte(deadDBBody))
					return
				}
				_, _ = w.Write([]byte(datasetBody(1)))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))

		stdout, stderr, err := runMbx(t, "overview", "--url", srv.URL, "--api-key", "k")
		srv.Close()

		if !gjson.Valid(stdout) || !gjson.Get(stdout, "url").Exists() {
			t.Errorf("%s: the JSON object must be printed either way, got: %q", tc.name, stdout)
		}
		if tc.wantExit == 0 {
			if err != nil {
				t.Errorf("%s: expected exit 0, got: %v", tc.name, err)
			}
			if tc.deadDB {
				h := gjson.Get(stdout, "database_health.0")
				if h.Get("ok").Bool() || h.Get("kind").String() != "database_unreachable" ||
					h.Get("error").String() != "Failed to create connection" {
					t.Errorf("%s: expected database 2 reported unreachable, got: %s", tc.name, h.Raw)
				}
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: expected an error", tc.name)
			continue
		}
		var apiErr *client.APIError
		if !errors.As(err, &apiErr) {
			t.Errorf("%s: expected the underlying *client.APIError, got %T: %v", tc.name, err, err)
		}
		if got := exitCodeOf(err); got != tc.wantExit {
			t.Errorf("%s: exit code = %d, want %d", tc.name, got, tc.wantExit)
		}
		if !strings.Contains(err.Error(), tc.wantErrSub) {
			t.Errorf("%s: expected %q in the error, got: %v", tc.name, tc.wantErrSub, err)
		}
		if !gjson.Get(stdout, "errors").IsArray() {
			t.Errorf("%s: expected the errors array in the JSON, got: %s", tc.name, stdout)
		}
		if lines := envelopeLines(stderr); len(lines) != 1 || gjson.Get(lines[0], "error.kind").String() != "auth_failed" {
			t.Errorf("%s: expected one auth_failed envelope, got: %q", tc.name, lines)
		}
	}
}

// TestOverview_DeepReportsFailedExecute pins that `overview --deep` reports
// a card whose execute failed in a 202 body as execute_error — it used to
// read the failed body's row_count and report execute_row_count: 0. A
// failing card does not change the exit code.
func TestOverview_DeepReportsFailedExecute(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/user/current":
			_, _ = w.Write([]byte(`{"id":1}`))
		case "/api/database":
			_, _ = w.Write([]byte(`{"data":[]}`))
		case "/api/card/11", "/api/card/12":
			_, _ = w.Write([]byte(`{"name":"card","database_id":2}`))
		case "/api/card/11/query":
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(datasetBody(3)))
		case "/api/card/12/query":
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(deadDBBody))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Seed the aliases store in an isolated config dir, then run without
	// re-isolating (runMbx would point at a fresh, empty one).
	isolateConfigEnv(t)
	store, err := aliases.Load()
	if err != nil {
		t.Fatalf("aliases.Load: %v", err)
	}
	for id, name := range map[int]string{11: "good", 12: "bad"} {
		store.Set(aliases.Alias{Alias: name, CardID: id, DatabaseID: 2, Name: name, UpdatedAt: time.Now().UTC().Format(time.RFC3339)})
	}
	if err := aliases.Save(store); err != nil {
		t.Fatalf("aliases.Save: %v", err)
	}

	stdout, _, runErr := executeMbx(t, "overview", "--deep", "--url", srv.URL, "--api-key", "k")
	if runErr != nil {
		t.Fatalf("a failing card must not fail overview, got: %v", runErr)
	}
	byAlias := map[string]gjson.Result{}
	for _, c := range gjson.Get(stdout, "named_cards").Array() {
		byAlias[c.Get("alias").String()] = c
	}
	good, bad := byAlias["good"], byAlias["bad"]
	if good.Get("execute_row_count").Int() != 3 || good.Get("execute_error").Exists() {
		t.Errorf("expected the good card to report 3 rows, got: %s", good.Raw)
	}
	if !strings.Contains(bad.Get("execute_error").String(), "Failed to create connection") {
		t.Errorf("expected execute_error on the failed card, got: %s", bad.Raw)
	}
	if bad.Get("execute_row_count").Exists() {
		t.Errorf("a failed execute must not report execute_row_count: %s", bad.Raw)
	}
}
