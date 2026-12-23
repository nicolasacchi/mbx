package commands

import (
	"strings"
	"testing"
)

// Subcommand pages name every global flag in a few lines; the root page has the
// descriptions.
func TestHelp_GlobalFlags(t *testing.T) {
	_, got, ok := strings.Cut(queryCmd.UsageString(), "\nGlobal Flags:\n")
	if !ok {
		t.Fatal("no Global Flags block")
	}
	want := `  --compact, --database <id, name or alias; default: default_db in config.toml or MBX_DEFAULT_DB>,
  --dry-run, --jq <gjson, not jq>, --json, --project <name in config.toml>,
  --timeout <e.g. 2m; not retried> (60s), --timing, -v/--verbose, --yes (=--confirm);
  credentials (--api-key, --url) and details: mbx --help
`
	if got != want {
		t.Errorf("global block:\n%s\nwant:\n%s", got, want)
	}

	if root := rootCmd.UsageString(); !strings.Contains(root, "Metabase API key (overrides METABASE_API_KEY env / config)") {
		t.Errorf("root help lost the descriptions:\n%s", root)
	}
}
