package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/nicolasacchi/clicore/confirm"
	"github.com/nicolasacchi/mbx/internal/aliases"
	"github.com/nicolasacchi/mbx/internal/client"
	"github.com/nicolasacchi/mbx/internal/config"
	"github.com/nicolasacchi/mbx/internal/output"
)

var (
	urlFlag      string
	apiKeyFlag   string
	projectFlag  string
	jsonFlag     bool
	jqFlag       string
	verboseFlag  bool
	timeoutFlag  string
	yesFlag      bool
	dryRunFlag   bool
	databaseFlag string
	compactFlag  bool
	timingFlag   bool
)

// agentMode reports whether the CLI is being invoked under Claude Code or
// any caller that sets CLAUDECODE=1 / MBX_AGENT_MODE=1. Drives compact
// JSON output and the default --rows 100 cap.
func agentMode() bool {
	return os.Getenv("CLAUDECODE") == "1" || os.Getenv("MBX_AGENT_MODE") == "1"
}

var rootCmd = &cobra.Command{
	Use:           "mbx",
	Short:         "mbx — Metabase Explorer CLI",
	Long:          "Agentic-first CLI for Metabase. JSON output, gjson --jq filters, opinionated --database 2 default for ordini queries, dynamic card aliases.",
	SilenceUsage:  true,
	SilenceErrors: true,
}

func SetVersion(v string) { rootCmd.Version = v }

// Execute runs the command tree. It is the one place the structured error
// envelope is emitted: every failure prints a single {"error":{...}} JSON
// line to stderr here, before main prints the human "error: ..." line.
func Execute() error {
	typeUsageErrorsOnce.Do(func() { typeUsageErrors(rootCmd) })
	err := rootCmd.Execute()
	if err == nil || errors.Is(err, client.ErrDryRun) {
		return nil // ErrDryRun: --dry-run suppressed a write; the preview was printed
	}
	err = typedUnknownCommand(err)
	writeErrorEnvelope(rootCmd.ErrOrStderr(), err)
	return err
}

// --- usage errors -----------------------------------------------------------
//
// cobra reports a bad invocation — an unknown or malformed flag, the wrong
// number of positional arguments, an unknown command — as a plain error,
// which used to exit 1 with kind "client_error", indistinguishable from a
// runtime failure. These hooks turn them into *validationError (kind
// "validation", exit 3) while keeping cobra's message. An unknown subcommand
// of a command group (`mbx cards bogus`) was worse — cobra reports no error
// for it at all — and is handled by rejectUnknownSubcommand.

var typeUsageErrorsOnce sync.Once

// asUsageError types an untyped cobra usage error as a validation error. An
// error that already carries an exit code is left alone.
func asUsageError(err error) error {
	if err == nil {
		return nil
	}
	var typed interface{ ExitCode() int }
	if errors.As(err, &typed) {
		return err
	}
	return &validationError{msg: err.Error()}
}

// typeUsageErrors walks the command tree once (Execute calls it before the
// first run, after every init() has attached its subcommands) and wraps each
// command's positional-argument validator. Flag-parse errors are typed by
// the root's flag error func, which every subcommand inherits. Command groups
// additionally get rejectUnknownSubcommand.
func typeUsageErrors(cmd *cobra.Command) {
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return asUsageError(err) })
	// cobra adds its `completion` group lazily, inside Execute — after this
	// walk. Adding it now (idempotent: cobra skips it when it already exists)
	// lets the walk cover it like every other group.
	cmd.InitDefaultCompletionCmd()
	// rejectUnknownSubcommand makes the groups runnable, and cobra's usage
	// text opens with a "mbx cards [flags]" line for a runnable command. A
	// group is only runnable to print its help, so keep its usage as it was
	// ("mbx cards [command]" alone): show that line for commands without
	// subcommands only. One template for the whole tree — subcommands inherit
	// it, and for them the condition is what it always was.
	cmd.SetUsageTemplate(strings.Replace(cmd.UsageTemplate(),
		"{{if .Runnable}}", "{{if and .Runnable (not .HasSubCommands)}}", 1))
	var wrap func(c *cobra.Command)
	wrap = func(c *cobra.Command) {
		if c.HasParent() && c.HasSubCommands() && !c.Runnable() {
			rejectUnknownSubcommand(c)
		}
		if validate := c.Args; validate != nil {
			c.Args = func(cc *cobra.Command, args []string) error {
				return asUsageError(validate(cc, args))
			}
		}
		for _, sub := range c.Commands() {
			wrap(sub)
		}
	}
	wrap(cmd)
}

// rejectUnknownSubcommand makes a command group (`mbx cards`, `mbx config`, …
// — a command that only exists to hold subcommands) fail on a subcommand it
// does not have.
//
// cobra only checks subcommand names at the root: `mbx bogus` is an "unknown
// command" error, but `mbx cards bogus` resolves to the non-runnable `cards`
// group with a stray argument, for which cobra prints the group's help and
// returns nil — exit 0. A typo'd subcommand in a script or an agent loop
// (`mbx cards exec 53`) therefore looked like a success that printed nothing
// useful. cobra bails out with that help before it validates arguments, so
// the group has to be runnable for a validator to be consulted at all:
//
//   - Args rejects any positional argument with a validation error (exit 3)
//     naming the unknown subcommand and listing the real ones.
//   - RunE prints the group's help — what `mbx cards` with no subcommand has
//     always done, still exit 0. (`mbx cards bogus --help` also still prints
//     help: cobra handles --help before arguments.)
//
// Applied from typeUsageErrors' tree walk rather than per command file, so a
// group added later is covered without anyone remembering to opt in.
func rejectUnknownSubcommand(group *cobra.Command) {
	group.Args = func(c *cobra.Command, args []string) error {
		if len(args) == 0 {
			return nil
		}
		return unknownSubcommandError(c, args[0])
	}
	group.RunE = func(c *cobra.Command, _ []string) error { return c.Help() }
}

// unknownSubcommandError is the validation error for `mbx <group> <name>`
// where the group has no subcommand <name>. One line (it also becomes the
// envelope message), opening like cobra's own root-level wording.
func unknownSubcommandError(group *cobra.Command, name string) error {
	var available []string
	for _, sub := range group.Commands() {
		if sub.IsAvailableCommand() {
			available = append(available, sub.Name())
		}
	}
	if group.SuggestionsMinimumDistance <= 0 {
		group.SuggestionsMinimumDistance = 2 // cobra's own default for "did you mean"
	}
	didYouMean := ""
	if s := group.SuggestionsFor(name); len(s) > 0 {
		didYouMean = fmt.Sprintf(" — did you mean %q?", s[0])
	}
	return validationErrorf("unknown command %q for %q%s (available: %s; see '%s --help')",
		name, group.CommandPath(), didYouMean, strings.Join(available, ", "), group.CommandPath())
}

// typedUnknownCommand types cobra's `unknown command "x" for "mbx"` error.
// It is produced while cobra locates the command, before any validator or
// hook of ours runs, so it can only be recognized here by its message.
func typedUnknownCommand(err error) error {
	var typed interface{ ExitCode() int }
	if errors.As(err, &typed) || !strings.HasPrefix(err.Error(), "unknown command ") {
		return err
	}
	return &validationError{msg: err.Error()}
}

func init() {
	rootCmd.PersistentFlags().StringVar(&urlFlag, "url", "", "Metabase URL (overrides METABASE_URL env / config)")
	rootCmd.PersistentFlags().StringVar(&apiKeyFlag, "api-key", "", "Metabase API key (overrides METABASE_API_KEY env / config)")
	rootCmd.PersistentFlags().StringVar(&projectFlag, "project", "", "Named project block from ~/.config/mbx/config.toml")
	rootCmd.PersistentFlags().BoolVar(&jsonFlag, "json", false, "Force JSON output even on TTY")
	rootCmd.PersistentFlags().StringVar(&jqFlag, "jq", "", "gjson filter expression (NOT real jq)")
	rootCmd.PersistentFlags().BoolVarP(&verboseFlag, "verbose", "v", false, "Log HTTP requests to stderr")
	rootCmd.PersistentFlags().StringVar(&timeoutFlag, "timeout", "60s", "HTTP timeout (e.g. 60s, 2m)")
	rootCmd.PersistentFlags().BoolVar(&yesFlag, "yes", false, "Confirm destructive/write commands")
	rootCmd.PersistentFlags().BoolVar(&yesFlag, "confirm", false, "Alias for --yes (confirm destructive/write commands)")
	rootCmd.PersistentFlags().BoolVar(&dryRunFlag, "dry-run", false, "Preview a write command's request without sending it")
	rootCmd.PersistentFlags().StringVar(&databaseFlag, "database", "", "Metabase database: prod|clickhouse|ops|internal, an alias from the project's db_aliases, or a numeric id (default: project default, DB 2). Named aliases resolve live against GET /api/database.")
	rootCmd.PersistentFlags().BoolVar(&compactFlag, "compact", false, "Force compact JSON output (auto when CLAUDECODE=1)")
	rootCmd.PersistentFlags().BoolVar(&timingFlag, "timing", false, "Log HTTP wall + server timing to stderr")

	rootCmd.AddCommand(
		configCmd,
		queryCmd,
		schemaCmd,
		databasesCmd,
		tablesCmd,
		cardsCmd,
		dashboardsCmd,
		collectionsCmd,
		searchCmd,
		usersCmd,
		aliasesCmd,
		playgroundCmd,
		overviewCmd,
		activityCmd,
		ordiniKpiCmd,
	)
}

// getClient resolves credentials and constructs the HTTP client.
func getClient() (*client.Client, *config.Credentials, error) {
	creds, err := config.LoadCredentials(urlFlag, apiKeyFlag, projectFlag)
	if err != nil {
		return nil, nil, err
	}
	printCredentialNotes(creds) // each creds.Warnings entry -> stderr "note: ..."
	useGotchaProfile(creds)     // bind the schema-gotcha table to this instance
	if verboseFlag {
		client.SetVerboseDest(os.Stderr)
	}
	if timingFlag {
		client.SetTimingDest(os.Stderr)
	}
	output.SetCompact(compactFlag || agentMode())
	timeout, err := time.ParseDuration(timeoutFlag)
	if err != nil {
		return nil, nil, validationErrorf("invalid --timeout %q: %v", timeoutFlag, err)
	}
	c := client.New(creds.URL, creds.APIKey, creds.WriteAPIKey, verboseFlag, timeout)
	if timingFlag {
		c.SetTiming(true)
	}
	c.SetDryRun(dryRunFlag)
	return c, creds, nil
}

// resolveDB resolves --database (numeric id, named alias, or unset →
// creds.DefaultDB) and echoes the result to stderr. Sole resolution point
// for query/schema/tables/playground/ordini-kpi (W3) — running a query
// against the wrong DB is otherwise indistinguishable from "no data".
//
// Numeric ids — including the unset→default case and the legacy "0" spelling
// of "use the default" — resolve without a network round-trip and echo bare
// ("database: 2"). Named aliases (the built-in prod/clickhouse/ops/internal
// plus the project's db_aliases) fetch GET /api/database live (cached for
// the process, see dbalias.go) to match on engine+name rather than a
// hardcoded id, so a retired/renamed DB fails closed with "alias not found"
// — and a pattern matching several databases with "ambiguous" — instead of
// silently resolving to a stale or arbitrary id.
func resolveDB(c *client.Client, creds *config.Credentials) (int, error) {
	entry, err := resolveDBTarget(c, creds)
	return entry.ID, err
}

// resolveDBTarget is resolveDB for a caller that also wants what resolution
// learned about the database for free: Name and Engine are set when a named
// alias was used (the live listing was fetched anyway), empty for a numeric
// id.
func resolveDBTarget(c *client.Client, creds *config.Credentials) (dbEntry, error) {
	entry, err := resolveDBEntry(c, creds, databaseFlag)
	if err != nil {
		return dbEntry{}, err
	}
	echoResolvedDB(entry.ID, entry.Name)
	return entry, nil
}

// resolveDBValue is resolveDB's core, split out so callers with special
// handling for the raw flag value (tables.go's "--database 0 shows every
// DB" behavior) and tests can drive it directly without touching the
// package-level databaseFlag var. name is "" when resolution didn't need
// (or couldn't cheaply get) a live listing — callers echo bare in that case.
func resolveDBValue(c *client.Client, creds *config.Credentials, raw string) (id int, name string, err error) {
	entry, err := resolveDBEntry(c, creds, raw)
	return entry.ID, entry.Name, err
}

// resolveDBEntry resolves one raw --database value, without echoing.
func resolveDBEntry(c *client.Client, creds *config.Credentials, raw string) (dbEntry, error) {
	if raw == "" || raw == "0" {
		return dbEntry{ID: creds.DefaultDB}, nil
	}
	if n, ok := aliases.ParseInt(raw); ok {
		return dbEntry{ID: n}, nil
	}
	return resolveDBAliasLive(c, creds, raw)
}

// echoResolvedDB prints "database: <id> (<name>)" to stderr — bare id when
// the name isn't cheaply known. Shared by resolveDB (flag resolution) and
// `cards execute` (echoing the card's authoritative database_id).
func echoResolvedDB(id int, name string) {
	if name != "" {
		fmt.Fprintf(os.Stderr, "database: %d (%s)\n", id, name)
		return
	}
	fmt.Fprintf(os.Stderr, "database: %d\n", id)
}

// wantsWrite reports whether the operator has confirmed a write: --yes (or
// its --confirm alias — same underlying var), or the MBX_CONFIRM=1/true env
// fallback.
func wantsWrite() bool {
	if yesFlag {
		return true
	}
	v := os.Getenv("MBX_CONFIRM")
	return v == "1" || v == "true"
}

// gate wraps clicore's confirm.Gate with mbx's --yes/--dry-run/MBX_CONFIRM
// wiring for write commands that support --dry-run. handled=true means the
// caller must return immediately: --dry-run printed action to cmd's output
// (err nil, exit 0), or the gate refused (err is a write_locked APIError,
// exit 6). Callers build `action` themselves with the concrete method/path/
// body they're about to send — that's what gets echoed on --dry-run — rather
// than relying on Gate's generic one-line wording alone.
func gate(cmd *cobra.Command, action string) (bool, error) {
	return confirm.Gate(cmd.OutOrStdout(), wantsWrite(), dryRunFlag, action)
}

func ctxBg() context.Context { return context.Background() }
