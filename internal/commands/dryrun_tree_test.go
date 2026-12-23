package commands

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
)

var readOnlyPostPath = regexp.MustCompile(`^/api/(dataset(/csv)?|card/\d+/query(/\w+)?)$`)

func leafCommands(c *cobra.Command, out *[]*cobra.Command) {
	subs := c.Commands()
	if len(subs) == 0 {
		*out = append(*out, c)
		return
	}
	for _, s := range subs {
		leafCommands(s, out)
	}
}

// TestDryRun_WholeTreeSendsNoWrites runs every leaf command with --dry-run
// --yes against a fake server and fails if any state-changing request
// (anything but GET or a read-only POST) arrives.
func TestDryRun_WholeTreeSendsNoWrites(t *testing.T) {
	disablePrewarm = true
	defer func() { disablePrewarm = false }()
	var mu sync.Mutex
	var writes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		isRead := r.Method == http.MethodGet || r.Method == http.MethodHead ||
			(r.Method == http.MethodPost && readOnlyPostPath.MatchString(r.URL.Path))
		if !isRead {
			mu.Lock()
			writes = append(writes, r.Method+" "+r.URL.Path)
			mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"id":1,"dashcards":[],"data":{"rows":[],"cols":[]}}`))
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("MBX_DEFAULT_DB", "2") // without it cards create stops too early
	// Without seeds aliases sync stops before any request.
	writePrivateFile(t, aliasSeedsFileName, aliasSeedsFixture)
	captureStdout(t)
	resetGateFlags(t)

	var leaves []*cobra.Command
	leafCommands(rootCmd, &leaves)
	extra := map[string][]string{
		"mbx cards create":        {"--name", "x", "--sql", "select 1"},
		"mbx dashboards create":   {"--name", "x"},
		"mbx dashboards add-card": {"1", "2"},
	}
	for _, leaf := range leaves {
		path := leaf.CommandPath()
		if strings.HasPrefix(path, "mbx config") || path == "mbx completion" || strings.HasPrefix(path, "mbx completion") || path == "mbx help" {
			continue // local-only
		}
		args := strings.Fields(strings.TrimPrefix(path, "mbx "))
		if e, ok := extra[path]; ok {
			args = append(args, e...)
		} else if leaf.Args != nil {
			args = append(args, "1")
		}
		args = append(args, "--dry-run", "--yes", "--url", srv.URL, "--api-key", "k")
		rootCmd.SetArgs(args)
		rootCmd.SetOut(io.Discard)
		rootCmd.SetErr(io.Discard)
		_ = Execute() // validation errors are fine; only writes matter
	}
	rootCmd.SetOut(nil)
	rootCmd.SetErr(nil)
	if len(writes) > 0 {
		t.Fatalf("--dry-run sent state-changing requests: %v", writes)
	}
}
