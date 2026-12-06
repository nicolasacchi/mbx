// Package config loads multi-instance Metabase credentials from
// ~/.config/mbx/config.toml and resolves them as a unit: an API key is only
// ever sent to the URL it was configured alongside (see LoadCredentials).
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"
	cliconfig "github.com/nicolasacchi/clicore/config"
)

const (
	EnvURL          = "METABASE_URL"
	EnvAPIKey       = "METABASE_API_KEY"
	EnvWriteAPIKey  = "MBX_WRITE_API_KEY" // optional separate key for write commands
	EnvDefaultDB    = "MBX_DEFAULT_DB"
	EnvAuditDB      = "MBX_AUDIT_DB" // id of the Metabase application DB exposed as a data source
	DefaultDatabase = 2              // default --database id when neither flag, env nor project default_db is set
)

// Source labels reported in Credentials.URLSource / APIKeySource /
// WriteAPIKeySource. A project source is SourceProjectPrefix + the project
// name ("project:production").
const (
	SourceFlag          = "flag"
	SourceEnv           = "env"
	SourceProjectPrefix = "project:"
)

// Credentials is the resolved set used by the HTTP client.
type Credentials struct {
	URL         string
	APIKey      string
	WriteAPIKey string // optional; falls back to APIKey if empty
	DefaultDB   int

	// Where each value came from: "flag", "env" or "project:<name>".
	// WriteAPIKeySource is "" when no separate write key is in use.
	URLSource         string
	APIKeySource      string
	WriteAPIKeySource string
	// ProjectName is the config project that was selected — the explicit
	// --project, else default_project — or "" when no project is in play.
	ProjectName string
	// Warnings are human-readable notes about the resolution (an explicit
	// --project overriding environment variables, a write key that was not
	// used). They never contain key material. Callers print them to stderr.
	Warnings []string

	// Instance profile of the selected project (all empty when credentials
	// come purely from flags/env with no project, or when the default
	// project describes a different host than the resolved URL).
	AuditDB    int                // MBX_AUDIT_DB or the project's audit_db; 0 = unset
	DBAliases  map[string]DBAlias // named --database aliases
	Gotchas    []Gotcha           // extra schema-gotcha lint entries; DB is always resolved (> 0)
	AliasSeeds []AliasSeed        // card-alias seeds for `mbx aliases sync`
}

// DBAlias is one [projects.<p>.db_aliases.<alias>] entry: a named --database
// alias matched live against GET /api/database on engine + name.
type DBAlias struct {
	Engine string `toml:"engine,omitempty"` // Metabase engine ("mysql", "clickhouse", …); "" = any
	Name   string `toml:"name,omitempty"`   // Go regexp matched case-insensitively against the database name; "" = any
}

// NameRegexp compiles Name the way it is meant to be matched: as a Go regexp,
// case-insensitively. An empty Name matches every database name. Load already
// rejects a pattern that does not compile, so for a loaded config this only
// fails if the value was changed afterwards.
func (a DBAlias) NameRegexp() (*regexp.Regexp, error) {
	return regexp.Compile("(?i)" + a.Name)
}

// Gotcha is one [[projects.<p>.gotchas]] entry: an extra schema-gotcha lint
// rule. In the file, DB 0/omitted means "the project's default DB";
// Credentials.Gotchas carries the resolved id.
type Gotcha struct {
	DB     int    `toml:"db,omitzero"`
	Table  string `toml:"table"`
	Column string `toml:"column"`
	Hint   string `toml:"hint"`
}

// AliasSeed is one [[projects.<p>.alias_seeds]] entry: a card alias and the
// search query `mbx aliases sync` resolves it with.
type AliasSeed struct {
	Alias  string `toml:"alias"`
	Search string `toml:"search"`
}

// Project is one entry in config.toml under [projects.<name>]. The fields
// after DefaultDB are the optional per-instance profile; they are left out of
// the file when unset so `config add` output stays lean (omitzero for the
// int: this TOML encoder's omitempty does not drop a zero number).
type Project struct {
	URL         string `toml:"url"`
	APIKey      string `toml:"api_key"`
	WriteAPIKey string `toml:"write_api_key"`
	DefaultDB   int    `toml:"default_db"`

	AuditDB    int                `toml:"audit_db,omitzero"`
	DBAliases  map[string]DBAlias `toml:"db_aliases,omitempty"`
	Gotchas    []Gotcha           `toml:"gotchas,omitempty"`
	AliasSeeds []AliasSeed        `toml:"alias_seeds,omitempty"`
}

// Config is the on-disk shape of ~/.config/mbx/config.toml.
type Config struct {
	DefaultProject string             `toml:"default_project"`
	Projects       map[string]Project `toml:"projects"`
}

// NoCredentialsError is returned when neither flag, env, nor config provides
// a URL or API key. Typed (W6) so main.go's errors.As probe
// (interface{ ExitCode() int }) maps it to the fleet-standard auth exit code
// (2) instead of the generic 1 every untyped error gets, and so
// `config doctor --json` can report kind:"auth_missing" without string-
// matching stderr.
type NoCredentialsError struct{}

func (e *NoCredentialsError) Error() string {
	return "METABASE_URL and METABASE_API_KEY required: set env vars or run 'mbx config add <name> --url <url> --api-key <key>'"
}

// Kind classifies the error for the structured A3 envelope — matches
// client.APIError's taxonomy (auth_failed, not_found, …) with a distinct
// value since this fires before any HTTP call is even attempted.
func (e *NoCredentialsError) Kind() string { return "auth_missing" }

// ExitCode maps to the fleet auth exit code (2) — same bucket as a live
// 401/403, since "no credentials" and "credentials rejected" are both auth
// failures from the operator's perspective.
func (e *NoCredentialsError) ExitCode() int { return 2 }

// InvalidURLSchemeError wraps a ValidateURLScheme failure surfaced from
// LoadCredentials (W14 — the scheme guard commands/config.go's `config add`
// already enforced now also covers every OTHER way a URL reaches the
// client: a hand-edited config.toml, METABASE_URL, --url). Typed so main.go's
// errors.As(interface{ ExitCode() int }) probe maps it to the fleet
// validation exit code (3) instead of the generic 1 an untyped error gets.
type InvalidURLSchemeError struct {
	msg string
}

func (e *InvalidURLSchemeError) Error() string { return e.msg }
func (e *InvalidURLSchemeError) Kind() string  { return "validation" }
func (e *InvalidURLSchemeError) ExitCode() int { return 3 }

// ConfigError reasons — a stable, machine-readable discriminator on top of
// the shared kind "config_error".
const (
	ReasonConfigFile         = "config_file"         // config.toml unreadable or not valid TOML
	ReasonInvalidProfile     = "invalid_profile"     // a project's profile fields fail validation
	ReasonNoConfigFile       = "no_config_file"      // --project given but there is no config file
	ReasonUnknownProject     = "unknown_project"     // --project / default_project names no [projects.*] block
	ReasonIncompleteProject  = "incomplete_project"  // --project selects a block without url / api_key
	ReasonCredentialMismatch = "credential_mismatch" // a key would be sent to a URL it was not paired with
	ReasonInvalidEnv         = "invalid_env"         // MBX_DEFAULT_DB / MBX_AUDIT_DB is not a positive integer
)

// ConfigError is every configuration problem that is neither "no credentials
// at all" (NoCredentialsError) nor a bad URL scheme (InvalidURLSchemeError):
// a malformed or unreadable config file, an unknown or incomplete project, a
// key/URL pairing mismatch, an invalid MBX_* numeric variable. Typed like
// InvalidURLSchemeError so main.go's errors.As(interface{ ExitCode() int })
// probe exits 3, and `config doctor` / error envelopes report kind
// "config_error".
type ConfigError struct {
	Reason string // one of the Reason* constants
	msg    string
	err    error // underlying cause (TOML / filesystem error); may be nil
}

func (e *ConfigError) Error() string { return e.msg }
func (e *ConfigError) Unwrap() error { return e.err }
func (e *ConfigError) Kind() string  { return "config_error" }
func (e *ConfigError) ExitCode() int { return 3 }

func configErrorf(reason, format string, args ...any) *ConfigError {
	return &ConfigError{Reason: reason, msg: fmt.Sprintf(format, args...)}
}

// ValidateURLScheme enforces SEC-001: only https:// is accepted for a
// remote host; http:// is allowed exclusively for localhost/127.0.0.1/::1
// (local Metabase dev instances / httptest-backed tests), hostname compared
// case-insensitively. Originally landed early (Wave 2) as a commands-package
// helper used only by `config add`; moved here (W14) as the single shared
// implementation so LoadCredentials can enforce it on every credential-
// resolution path, not just the one that writes a new config entry — a
// hand-edited config.toml or an env var pointing at a non-https host used
// to sail through unchecked.
//
// Returns a typed *InvalidURLSchemeError (not a plain error) so every
// caller — `config add`, LoadCredentials, any future one — gets the fleet
// validation exit code (3) for free instead of each needing its own wrap
// (a review-caught gap: `config add` originally called this, got a PLAIN
// error back, and exited 1 while LoadCredentials's separately-wrapped
// version of the identical failure exited 3 for the same underlying cause).
func ValidateURLScheme(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return &InvalidURLSchemeError{msg: fmt.Sprintf("invalid url %q: %v", raw, err)}
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		switch strings.ToLower(u.Hostname()) {
		case "localhost", "127.0.0.1", "::1":
			return nil
		}
		return &InvalidURLSchemeError{msg: fmt.Sprintf("url %q uses http:// for a non-local host %q — use https:// (http:// is only allowed for localhost/127.0.0.1)", raw, u.Hostname())}
	default:
		return &InvalidURLSchemeError{msg: fmt.Sprintf("url %q must use https:// (or http:// for localhost) — got scheme %q", raw, u.Scheme)}
	}
}

// ErrNoCredentials is the single shared *NoCredentialsError instance,
// returned unchanged by LoadCredentials — kept as a package var (rather than
// constructing a fresh error each time) so both direct equality checks
// (err == ErrNoCredentials, used by existing tests) and errors.Is/errors.As
// keep working against the one pre-typed sentinel.
var ErrNoCredentials error = &NoCredentialsError{}

// candidate is one possible origin of a credential value. pairedURL is the
// URL the same origin defines ("" when it defines none: a flag, or
// METABASE_API_KEY without METABASE_URL) — the host the value was configured
// for, and the only one it may be sent to.
type candidate struct {
	source    string
	value     string
	pairedURL string
}

func pick(cands []candidate) candidate {
	for _, c := range cands {
		if c.value != "" {
			return c
		}
	}
	return candidate{}
}

func trimURL(u string) string { return strings.TrimRight(u, "/") }

// sameURL reports whether a and b name the same Metabase instance. It is the
// one comparison used wherever a resolved URL is checked against the URL a
// key or a project was configured with (the key pairing checks, the "does the
// default project describe this host" check, the --project override note).
//
// A raw string compare is too strict for that: "https://A.example.com/" and
// "https://a.example.com", or "https://a.example.com:443" and
// "https://a.example.com", are one host, and treating them as two made a
// coherent URL/key pair fail the pairing check. Compared instead: the scheme,
// the hostname (both case-insensitively), the port with the scheme's default
// filled in (443 for https, 80 for http), and the path without trailing
// slashes. http vs https, another port and another path all stay different.
//
// A value that does not parse as an absolute URL falls back to the exact
// (slash-trimmed) string compare, so nothing unparseable is ever called equal
// to something else.
func sameURL(a, b string) bool {
	if trimURL(a) == trimURL(b) {
		return true
	}
	ka, okA := urlKey(a)
	kb, okB := urlKey(b)
	return okA && okB && ka == kb
}

// urlKey is the normalised identity sameURL compares. ok is false when raw is
// not an absolute URL with a host.
func urlKey(raw string) (key [4]string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return key, false
	}
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return [4]string{scheme, strings.ToLower(u.Hostname()), port, strings.TrimRight(u.EscapedPath(), "/")}, true
}

// describeSource renders a source label for a message: which flag or
// environment variable, or the "project:<name>" label as is.
func describeSource(source, envVar, flag string) string {
	switch source {
	case SourceFlag:
		return "the " + flag + " flag"
	case SourceEnv:
		return "the environment (" + envVar + ")"
	default:
		return source
	}
}

// LoadCredentials resolves credentials as a unit, so that an API key is never
// sent to a host it was not configured alongside.
//
//   - Explicit --project P: the config file must load and contain P. URL, API
//     key, write key and default DB come from P; METABASE_URL,
//     METABASE_API_KEY and MBX_WRITE_API_KEY are ignored (a note lands in
//     Credentials.Warnings when that changes the outcome).
//   - No --project: URL = --url > METABASE_URL > default project; API key =
//     --api-key > METABASE_API_KEY > default project; write key =
//     MBX_WRITE_API_KEY > default project.
//   - --url / --api-key override individually in both cases.
//
// After resolution each key is checked against the URL its own source
// defines (METABASE_URL for an environment key, the project's url for a
// project key), compared as URLs, not strings (sameURL: host case, a default
// port and a trailing slash do not make two hosts). A key is never sent to a
// URL other than its own: for the API key a mismatch fails resolution with a
// *ConfigError; a mismatched write key is left out with a note in
// Credentials.Warnings, and writes fall back to the API key. A key from
// --api-key is explicit and never checked; a key-only source (METABASE_API_KEY
// with no METABASE_URL) may pair with a URL from anywhere.
//
// default_db and the instance profile (audit_db, db_aliases, gotchas,
// alias_seeds) follow the same idea: without --project, the default project's
// values are applied only when the resolved URL is that project's url — they
// describe that instance, not whichever host --url / METABASE_URL points at.
// MBX_DEFAULT_DB and MBX_AUDIT_DB are ambient and apply regardless; an
// explicit --project always applies its own.
//
// A malformed or unreadable config file is always an error, even when flags
// or the environment could supply complete credentials.
func LoadCredentials(urlFlag, apiKeyFlag, projectFlag string) (*Credentials, error) {
	cfg, err := Load()
	if err != nil {
		return nil, err
	}

	explicit := projectFlag != ""
	var proj *Project
	projName := ""
	switch {
	case explicit:
		if cfg == nil {
			return nil, configErrorf(ReasonNoConfigFile,
				"--project %q given but there is no config file at %s — run 'mbx config add %s --url <url> --api-key <key>' or drop --project",
				projectFlag, pathForMessage(), projectFlag)
		}
		p, ok := cfg.Projects[projectFlag]
		if !ok {
			return nil, configErrorf(ReasonUnknownProject,
				"project %q not found in %s; available: %v", projectFlag, pathForMessage(), projectNames(cfg.Projects))
		}
		proj, projName = &p, projectFlag
	case cfg != nil && cfg.DefaultProject != "":
		p, ok := cfg.Projects[cfg.DefaultProject]
		if !ok {
			return nil, configErrorf(ReasonUnknownProject,
				"default_project %q not found in %s; available: %v", cfg.DefaultProject, pathForMessage(), projectNames(cfg.Projects))
		}
		proj, projName = &p, cfg.DefaultProject
	}

	envURL, envKey, envWrite := os.Getenv(EnvURL), os.Getenv(EnvAPIKey), os.Getenv(EnvWriteAPIKey)

	urlCands := []candidate{{source: SourceFlag, value: urlFlag}}
	keyCands := []candidate{{source: SourceFlag, value: apiKeyFlag}}
	var writeCands []candidate
	if !explicit {
		urlCands = append(urlCands, candidate{source: SourceEnv, value: envURL})
		keyCands = append(keyCands, candidate{source: SourceEnv, value: envKey, pairedURL: envURL})
		writeCands = append(writeCands, candidate{source: SourceEnv, value: envWrite, pairedURL: envURL})
	}
	if proj != nil {
		src := SourceProjectPrefix + projName
		urlCands = append(urlCands, candidate{source: src, value: proj.URL})
		keyCands = append(keyCands, candidate{source: src, value: proj.APIKey, pairedURL: proj.URL})
		writeCands = append(writeCands, candidate{source: src, value: proj.WriteAPIKey, pairedURL: proj.URL})
	}
	u, key, write := pick(urlCands), pick(keyCands), pick(writeCands)

	if u.value == "" || key.value == "" {
		if !explicit {
			return nil, ErrNoCredentials
		}
		// The environment is deliberately ignored here, so the generic
		// "METABASE_URL and METABASE_API_KEY required" would mislead.
		missing, flag := "url", "--url"
		if u.value != "" {
			missing, flag = "api_key", "--api-key"
		}
		return nil, configErrorf(ReasonIncompleteProject,
			"project %q in %s has no %s (and %s was not given; environment variables are ignored with --project)",
			projName, pathForMessage(), missing, flag)
	}

	creds := &Credentials{
		URL:          trimURL(u.value),
		APIKey:       key.value,
		URLSource:    u.source,
		APIKeySource: key.source,
		ProjectName:  projName,
	}
	urlFrom := describeSource(u.source, EnvURL, "--url")

	// Pairing check: API key. A hard failure — without a read key that
	// belongs to this URL there is nothing to run with.
	if key.pairedURL != "" && !sameURL(key.pairedURL, creds.URL) {
		return nil, configErrorf(ReasonCredentialMismatch,
			"refusing to send the API key from %s to %s (URL from %s): that key is configured for %s — pass --api-key explicitly for this URL, or use --project so URL and key come from one project",
			describeSource(key.source, EnvAPIKey, "--api-key"), creds.URL, urlFrom, trimURL(key.pairedURL))
	}

	// Pairing check: write key. Same rule — it is never sent to a URL it was
	// not configured alongside — but a mismatch is not fatal. By this point
	// the URL and the read key are a coherent pair, and the write key is an
	// optional extra from another source (typically the default project's
	// write_api_key while METABASE_URL + METABASE_API_KEY point at a second
	// instance). Failing there broke every command, reads and `config show`
	// included, over a key none of them would have used, with no flag to
	// override it. So the mismatched write key is dropped with a note, and
	// writes fall back to the read key, exactly as when no write key is
	// configured at all.
	if write.value != "" {
		if write.pairedURL == "" || sameURL(write.pairedURL, creds.URL) {
			creds.WriteAPIKey, creds.WriteAPIKeySource = write.value, write.source
		} else {
			creds.Warnings = append(creds.Warnings, fmt.Sprintf(
				"write key from %s is configured for %s, not %s — not used; writes will use the API key from %s",
				describeSource(write.source, EnvWriteAPIKey, ""), trimURL(write.pairedURL), creds.URL,
				describeSource(key.source, EnvAPIKey, "--api-key")))
		}
	}

	if explicit {
		// Name only the variables whose value actually lost; an environment
		// that merely repeats the project is not worth a note.
		var ignored []string
		if envURL != "" && urlFlag == "" && !sameURL(envURL, creds.URL) {
			ignored = append(ignored, EnvURL)
		}
		if envKey != "" && apiKeyFlag == "" && envKey != creds.APIKey {
			ignored = append(ignored, EnvAPIKey)
		}
		if envWrite != "" && envWrite != creds.WriteAPIKey {
			ignored = append(ignored, EnvWriteAPIKey)
		}
		if len(ignored) > 0 {
			creds.Warnings = append(creds.Warnings, fmt.Sprintf(
				"--project %s overrides %s from the environment", projName, strings.Join(ignored, ", ")))
		}
	}

	envDefaultDB, err := positiveIntEnv(EnvDefaultDB)
	if err != nil {
		return nil, err
	}
	envAuditDB, err := positiveIntEnv(EnvAuditDB)
	if err != nil {
		return nil, err
	}
	// The implicit default project only lends its default_db and instance
	// profile to the host it describes. Without --project the URL can come
	// from --url or METABASE_URL; when that is another host than the default
	// project's url, the project's database ids, aliases, gotchas and alias
	// seeds describe a different Metabase and are left out (same comparison
	// as the key pairing check above; the project's keys cannot be in use
	// either, so it is shadowed entirely and no note is needed). An explicit
	// --project is the caller naming the unit, so its settings always apply.
	settings := proj
	if !explicit && proj != nil && proj.URL != "" && !sameURL(proj.URL, creds.URL) {
		settings = nil
	}

	projDefaultDB, projAuditDB := 0, 0
	if settings != nil {
		projDefaultDB, projAuditDB = settings.DefaultDB, settings.AuditDB
	}
	if explicit {
		// The named project is the unit: its ids beat ambient MBX_* values.
		creds.DefaultDB = firstPositive(projDefaultDB, envDefaultDB, DefaultDatabase)
		creds.AuditDB = firstPositive(projAuditDB, envAuditDB)
	} else {
		creds.DefaultDB = firstPositive(envDefaultDB, projDefaultDB, DefaultDatabase)
		creds.AuditDB = firstPositive(envAuditDB, projAuditDB)
	}

	if settings != nil {
		if len(settings.DBAliases) > 0 {
			creds.DBAliases = make(map[string]DBAlias, len(settings.DBAliases))
			for k, v := range settings.DBAliases {
				creds.DBAliases[k] = v
			}
		}
		// "db = 0 / omitted" means the project's own default DB — not an
		// MBX_DEFAULT_DB override, which re-points queries, not the schema
		// the gotcha was written about.
		gotchaDB := firstPositive(projDefaultDB, DefaultDatabase)
		for _, g := range settings.Gotchas {
			if g.DB == 0 {
				g.DB = gotchaDB
			}
			creds.Gotchas = append(creds.Gotchas, g)
		}
		creds.AliasSeeds = append(creds.AliasSeeds, settings.AliasSeeds...)
	}

	// W14 — enforce the scheme guard on every resolution path (flag, env,
	// project block), not just `config add`'s write path. ValidateURLScheme
	// already returns a typed *InvalidURLSchemeError, so no extra wrap here.
	if err := ValidateURLScheme(creds.URL); err != nil {
		return nil, err
	}

	return creds, nil
}

// positiveIntEnv parses an optional MBX_* id variable strictly: unset/empty
// is 0, anything else must be a whole positive decimal ("2abc", "0", "-1" and
// " 2" are all errors rather than silently ignored).
func positiveIntEnv(name string) (int, error) {
	v := os.Getenv(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, configErrorf(ReasonInvalidEnv, "invalid %s=%q: must be a positive integer database id", name, v)
	}
	return n, nil
}

func firstPositive(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

// pathForMessage is Path() for use inside an error message.
func pathForMessage() string {
	p, err := Path()
	if err != nil {
		return "the mbx config file"
	}
	return p
}

// Load reads ~/.config/mbx/config.toml and validates every project's profile
// fields. A missing file returns (nil, nil) — as does a config path that
// cannot exist (a non-directory path component, or no resolvable home
// directory). Any other failure — unreadable file, invalid TOML, invalid
// profile — is a *ConfigError.
func Load() (*Config, error) {
	path, err := Path()
	if err != nil {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	if err != nil {
		return nil, &ConfigError{Reason: ReasonConfigFile, msg: fmt.Sprintf("cannot read config file %s: %v", path, err), err: err}
	}
	var cfg Config
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return nil, &ConfigError{Reason: ReasonConfigFile, msg: fmt.Sprintf("config file %s is not valid TOML: %v — fix or remove the file", path, err), err: err}
	}
	if cfg.Projects == nil {
		cfg.Projects = map[string]Project{}
	}
	for _, name := range projectNames(cfg.Projects) {
		if err := validateProfile(cfg.Projects[name]); err != nil {
			return nil, configErrorf(ReasonInvalidProfile, "config file %s: [projects.%s] %v", path, name, err)
		}
	}
	return &cfg, nil
}

// validateProfile checks one project's instance-profile fields. Returned
// errors are fragments; Load prefixes the file and project.
func validateProfile(p Project) error {
	if p.AuditDB < 0 {
		return fmt.Errorf("audit_db = %d: must be a positive database id (or omitted)", p.AuditDB)
	}
	aliasNames := make([]string, 0, len(p.DBAliases))
	for k := range p.DBAliases {
		aliasNames = append(aliasNames, k)
	}
	sort.Strings(aliasNames)
	for _, k := range aliasNames {
		a := p.DBAliases[k]
		if k == "" {
			return errors.New("db_aliases: alias name must not be empty")
		}
		if a.Engine == "" && a.Name == "" {
			return fmt.Errorf("db_aliases.%s: needs engine and/or name (an empty entry would match every database)", k)
		}
		if _, err := a.NameRegexp(); err != nil {
			return fmt.Errorf("db_aliases.%s: name %q is not a valid regexp: %v", k, a.Name, err)
		}
	}
	for i, g := range p.Gotchas {
		if g.Table == "" || g.Column == "" || g.Hint == "" {
			return fmt.Errorf("gotchas[%d]: table, column and hint are all required", i)
		}
		if g.DB < 0 {
			return fmt.Errorf("gotchas[%d]: db = %d: must be a positive database id (or 0/omitted for the project's default DB)", i, g.DB)
		}
	}
	for i, s := range p.AliasSeeds {
		if s.Alias == "" || s.Search == "" {
			return fmt.Errorf("alias_seeds[%d]: alias and search are both required", i)
		}
	}
	return nil
}

// Save writes the config to ~/.config/mbx/config.toml (mode 0600) atomically
// (temp+rename via clicore) so an interrupted encode can't corrupt a config
// that already holds credentials — replaces the prior O_TRUNC write.
func Save(cfg *Config) error {
	path, err := Path()
	if err != nil {
		return err
	}
	return cliconfig.SaveTOML(path, cfg)
}

// Path returns the config file path: $XDG_CONFIG_HOME/mbx/config.toml or ~/.config/mbx/config.toml.
func Path() (string, error) {
	if v := os.Getenv("XDG_CONFIG_HOME"); v != "" {
		return filepath.Join(v, "mbx", "config.toml"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "mbx", "config.toml"), nil
}

// projectNames returns the project names sorted, for stable error messages
// and a deterministic validation order.
func projectNames(m map[string]Project) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
