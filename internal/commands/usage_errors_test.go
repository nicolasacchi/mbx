package commands

// Usage mistakes that used to exit 0 or 1 where their peers exit 3: an alias
// that does not exist, a subcommand a group does not have. Plus the envelope
// encoding they are reported through.

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/tidwall/gjson"
)

// assertValidation checks one rejected invocation: an error, exit 3, exactly
// one envelope of kind "validation". Returns the envelope's message.
func assertValidation(t *testing.T, stderr string, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("expected a validation error")
	}
	if got := exitCodeOf(err); got != 3 {
		t.Errorf("exit code = %d, want 3 (%v)", got, err)
	}
	lines := envelopeLines(stderr)
	if len(lines) != 1 {
		t.Fatalf("expected exactly one envelope line, got %d: %q", len(lines), stderr)
	}
	if got := gjson.Get(lines[0], "error.kind").String(); got != "validation" {
		t.Errorf("kind = %q, want validation: %s", got, lines[0])
	}
	return gjson.Get(lines[0], "error.message").String()
}

// TestUnknownAlias_IsValidation: an alias that is not in aliases.toml is the
// caller's input being wrong — exit 3 like a malformed id, not the generic 1 —
// and it is decided locally: no request is sent.
func TestUnknownAlias_IsValidation(t *testing.T) {
	srv := failIfCalled(t)
	defer srv.Close()

	for _, sub := range []string{"execute", "get", "metadata", "export", "revisions", "dashboards"} {
		t.Run(sub, func(t *testing.T) {
			stdout, stderr, err := runMbx(t, "cards", sub, "nosuchalias", "--url", srv.URL, "--api-key", "k")
			msg := assertValidation(t, stderr, err)
			if !strings.Contains(msg, `"nosuchalias"`) || !strings.Contains(msg, "mbx aliases") {
				t.Errorf("message should name the alias and point at 'mbx aliases', got: %q", msg)
			}
			if stdout != "" {
				t.Errorf("nothing expected on stdout, got: %q", stdout)
			}
		})
	}

	// dashboards add-card resolves its <card> through the same plumbing.
	t.Run("dashboards add-card", func(t *testing.T) {
		_, stderr, err := runMbx(t, "dashboards", "add-card", "100", "nosuchalias", "--yes", "--url", srv.URL, "--api-key", "k")
		assertValidation(t, stderr, err)
	})
}

// commandGroups returns the path (below the root) of every command that
// holds subcommands, at any depth.
func commandGroups() [][]string {
	var out [][]string
	var walk func(c *cobra.Command, path []string)
	walk = func(c *cobra.Command, path []string) {
		for _, sub := range c.Commands() {
			subPath := append(append([]string(nil), path...), sub.Name())
			if sub.HasSubCommands() {
				out = append(out, subPath)
			}
			walk(sub, subPath)
		}
	}
	walk(rootCmd, nil)
	return out
}

// TestUnknownSubcommand_IsValidation: `mbx cards bogus` used to print the
// group's help and exit 0 (cobra only checks subcommand names at the root).
// Every group must now reject it — exit 3, naming the unknown subcommand —
// without the test having to list the groups by hand.
func TestUnknownSubcommand_IsValidation(t *testing.T) {
	srv := failIfCalled(t)
	defer srv.Close()

	// One run through Execute so the tree is fully built (the completion
	// group included) before it is walked.
	if _, _, err := runMbx(t, "config", "path"); err != nil {
		t.Fatalf("config path: %v", err)
	}
	groups := commandGroups()
	got := map[string]bool{}
	for _, g := range groups {
		got[strings.Join(g, " ")] = true
	}
	for _, want := range []string{"config", "cards", "dashboards", "databases", "tables", "collections", "aliases", "activity", "completion"} {
		if !got[want] {
			t.Errorf("expected %q among the command groups, got %v", want, groups)
		}
	}

	for _, g := range groups {
		t.Run(strings.Join(g, " "), func(t *testing.T) {
			args := append(append([]string(nil), g...), "bogus", "--url", srv.URL, "--api-key", "k")
			stdout, stderr, err := runMbx(t, args...)
			msg := assertValidation(t, stderr, err)
			path := "mbx " + strings.Join(g, " ")
			if !strings.Contains(msg, `unknown command "bogus"`) || !strings.Contains(msg, `"`+path+`"`) {
				t.Errorf("message should name the unknown subcommand and the group, got: %q", msg)
			}
			if !strings.Contains(msg, "available: ") || strings.Contains(msg, "\n") {
				t.Errorf("message should list the real subcommands on one line, got: %q", msg)
			}
			if stdout != "" {
				t.Errorf("a rejected subcommand must not print help (or anything) to stdout, got: %q", stdout)
			}
		})
	}
}

// TestUnknownSubcommand_Suggestion: a near miss gets a "did you mean", and the
// extra arguments after it do not change the verdict.
func TestUnknownSubcommand_Suggestion(t *testing.T) {
	srv := failIfCalled(t)
	defer srv.Close()

	_, stderr, err := runMbx(t, "cards", "exec", "53", "--url", srv.URL, "--api-key", "k")
	msg := assertValidation(t, stderr, err)
	if !strings.Contains(msg, `unknown command "exec" for "mbx cards"`) || !strings.Contains(msg, `did you mean "execute"?`) {
		t.Errorf("expected a suggestion for the near miss, got: %q", msg)
	}
	for _, sub := range []string{"list", "get", "execute", "export", "create", "metadata"} {
		if !strings.Contains(msg, sub) {
			t.Errorf("the message should list %q among the available subcommands: %q", sub, msg)
		}
	}
}

// TestGroupWithoutSubcommand_StillPrintsHelp: the other half of the contract —
// `mbx cards` on its own keeps printing the group's help and exits 0, as does
// --help, even after a bogus subcommand.
func TestGroupWithoutSubcommand_StillPrintsHelp(t *testing.T) {
	for _, args := range [][]string{
		{"cards"},
		{"config"},
		{"dashboards"},
		{"cards", "--help"},
		{"cards", "bogus", "--help"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			stdout, stderr, err := runMbx(t, args...)
			if err != nil {
				t.Fatalf("expected exit 0, got %v\n%s", err, stderr)
			}
			if lines := envelopeLines(stderr); len(lines) != 0 {
				t.Errorf("no envelope expected: %q", lines)
			}
			for _, want := range []string{"Usage:", "Available Commands:", "mbx " + args[0] + " [command]"} {
				if !strings.Contains(stdout, want) {
					t.Errorf("expected the group's help on stdout (missing %q), got:\n%s", want, stdout)
				}
			}
			// The group is runnable only to print this help: its usage must
			// not advertise a "mbx cards [flags]" invocation of its own.
			if strings.Contains(stdout, "mbx "+args[0]+" [flags]") {
				t.Errorf("a group's usage must stay \"[command]\" only, got:\n%s", stdout)
			}
		})
	}

	// A leaf command's usage line is unchanged by that.
	stdout, _, err := runMbx(t, "cards", "get", "--help")
	if err != nil || !strings.Contains(stdout, "mbx cards get <id|alias> [flags]") {
		t.Errorf("a leaf command's help must keep its usage line (err=%v):\n%s", err, stdout)
	}

	// A leaf command's own argument check is untouched.
	_, stderr, err := runMbx(t, "cards", "get")
	if msg := assertValidation(t, stderr, err); !strings.Contains(msg, "accepts 1 arg(s)") {
		t.Errorf("expected cobra's arg-count message for a leaf, got: %q", msg)
	}
	// And so is the root's.
	_, stderr, err = runMbx(t, "bogus")
	if msg := assertValidation(t, stderr, err); !strings.Contains(msg, `unknown command "bogus" for "mbx"`) {
		t.Errorf("expected the root's unknown-command message, got: %q", msg)
	}
}

// htmlEscapes are the escapes encoding/json writes for "<", ">" and "&" when
// HTML escaping is on. Assembled from two pieces so that this file never
// contains the escape sequences themselves.
var htmlEscapes = []string{`\u` + "003c", `\u` + "003e", `\u` + "0026"}

// TestWriteErrorEnvelope_NoHTMLEscaping: the envelope is JSON for a terminal
// and an agent, not for a web page — "<", ">" and "&" stay readable instead of
// becoming unicode escapes. It is still exactly one line.
func TestWriteErrorEnvelope_NoHTMLEscaping(t *testing.T) {
	const msg = "run 'mbx config add <name> --url <url> --api-key <key>' && retry\nsecond line\twith a \"quote\""
	var buf bytes.Buffer
	writeErrorEnvelope(&buf, errors.New(msg))
	out := buf.String()

	if !strings.HasSuffix(out, "\n") || strings.Count(out, "\n") != 1 {
		t.Fatalf("the envelope must be exactly one line, got: %q", out)
	}
	if !strings.HasPrefix(out, `{"error":`) {
		t.Errorf("the envelope must start with {\"error\": (agents match on it), got: %q", out)
	}
	for _, escaped := range htmlEscapes {
		if strings.Contains(out, escaped) {
			t.Errorf("the envelope must not HTML-escape (found %s): %s", escaped, out)
		}
	}
	for _, want := range []string{"<name>", "--url <url>", "<key>", "&& retry"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q verbatim in the envelope: %s", want, out)
		}
	}
	// Still valid JSON that decodes back to the exact message.
	var decoded struct {
		Error errorEnvelope `json:"error"`
	}
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("the envelope is not valid JSON: %v\n%s", err, out)
	}
	if decoded.Error.Message != msg || decoded.Error.Kind != "client_error" {
		t.Errorf("round trip changed the envelope: %+v", decoded.Error)
	}
}

// TestExecute_EnvelopeNotHTMLEscaped is the same through a real command: the
// "no config file" error suggests a command line with <url> / <key> in it.
func TestExecute_EnvelopeNotHTMLEscaped(t *testing.T) {
	_, stderr, err := runMbx(t, "databases", "list", "--project", "nope")
	if err == nil {
		t.Fatal("expected an error: --project with no config file")
	}
	lines := envelopeLines(stderr)
	if len(lines) != 1 {
		t.Fatalf("expected exactly one envelope line, got %d: %q", len(lines), stderr)
	}
	if !strings.Contains(lines[0], "--url <url> --api-key <key>") {
		t.Errorf("expected the remediation verbatim in the envelope, got: %s", lines[0])
	}
	for _, escaped := range htmlEscapes {
		if strings.Contains(lines[0], escaped) {
			t.Errorf("the envelope must not HTML-escape (found %s): %s", escaped, lines[0])
		}
	}
	if got := gjson.Get(lines[0], "error.kind").String(); got != "config_error" {
		t.Errorf("kind = %q, want config_error", got)
	}
}
