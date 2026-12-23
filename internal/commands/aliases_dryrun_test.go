package commands

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/nicolasacchi/mbx/internal/aliases"
)

// TestAliases_DryRunLeavesTheFile pins that --dry-run also covers the local
// alias file, which is not a request.
func TestAliases_DryRunLeavesTheFile(t *testing.T) {
	isolateConfigEnv(t)
	writePrivateFile(t, aliasSeedsFileName, aliasSeedsFixture)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/search" {
			_, _ = w.Write([]byte(`{"data":[{"id":101,"name":"Orders per status","database_id":2}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":101,"name":"Orders per status","database_id":2}`))
	}))
	defer srv.Close()
	urlFlag, apiKeyFlag = srv.URL, "test-key" // restored by isolateConfigEnv
	origDry, origCard := dryRunFlag, aliasesSetCardID
	dryRunFlag, aliasesSetCardID = true, 101
	defer func() { dryRunFlag, aliasesSetCardID = origDry, origCard }()

	path, err := aliases.Path()
	if err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]func() error{
		"sync": func() error { return aliasesSyncCmd.RunE(aliasesSyncCmd, nil) },
		"set":  func() error { return aliasesSetCmd.RunE(aliasesSetCmd, []string{"signups"}) },
	} {
		out := captureStderr(t, func() {
			if err := run(); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		})
		if !strings.Contains(out, "dry-run: would write") {
			t.Errorf("%s: stderr = %q", name, out)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s wrote %s under --dry-run", name, path)
		}
	}
}
