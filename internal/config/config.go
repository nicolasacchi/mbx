// Package config loads multi-instance Metabase credentials from
// ~/.config/mbx/config.toml and resolves them per-field
// (flag > env > project block > default_project).
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"
	cliconfig "github.com/nicolasacchi/clicore/config"
)

const (
	EnvURL         = "METABASE_URL"
	EnvAPIKey      = "METABASE_API_KEY"
	EnvWriteAPIKey = "MBX_WRITE_API_KEY" // optional separate key for write commands
	EnvDefaultDB   = "MBX_DEFAULT_DB"
)

// Credentials is the resolved set used by the HTTP client.
type Credentials struct {
	URL         string
	APIKey      string
	WriteAPIKey string      // optional; falls back to APIKey if empty
	DefaultDB   DatabaseRef // empty when no default is configured
}

// Project is one entry in config.toml under [projects.<name>].
type Project struct {
	URL         string      `toml:"url"`
	APIKey      string      `toml:"api_key"`
	WriteAPIKey string      `toml:"write_api_key"`
	DefaultDB   DatabaseRef `toml:"default_db,omitempty"`
}

// DatabaseRef names a database the way --database does: a numeric id, a live
// name or an alias. In TOML and JSON an id is a number, in TOML it may also be
// text. Empty means not set; so does the id 0.
type DatabaseRef string

// ParseDatabaseRef reads a flag or an environment variable.
func ParseDatabaseRef(s string) DatabaseRef {
	if s = strings.TrimSpace(s); s == "0" {
		return ""
	}
	return DatabaseRef(s)
}

func (r *DatabaseRef) UnmarshalTOML(v any) error {
	switch v := v.(type) {
	case int64:
		*r = ParseDatabaseRef(strconv.FormatInt(v, 10))
	case string:
		*r = ParseDatabaseRef(v)
	default:
		return fmt.Errorf("default_db must be a database id, name or alias, not %v", v)
	}
	return nil
}

func (r DatabaseRef) MarshalTOML() ([]byte, error) { return r.MarshalJSON() }

func (r DatabaseRef) MarshalJSON() ([]byte, error) {
	if n, err := strconv.Atoi(string(r)); err == nil && n > 0 {
		return []byte(strconv.Itoa(n)), nil
	}
	if r == "" {
		return []byte("null"), nil
	}
	return json.Marshal(string(r))
}

// Database is one entry in config.toml under [databases.<alias>]: the live
// Metabase database a --database alias stands for. There is no id on purpose:
// ids change, so the name is resolved against GET /api/database on every use.
type Database struct {
	Name   string `toml:"name"`
	Engine string `toml:"engine,omitempty"` // optional, e.g. "mysql"
}

// Config is the on-disk shape of ~/.config/mbx/config.toml.
type Config struct {
	DefaultProject string              `toml:"default_project"`
	DefaultDB      DatabaseRef         `toml:"default_db,omitempty"` // for every project without its own, and for credentials from the environment
	Projects       map[string]Project  `toml:"projects"`
	Databases      map[string]Database `toml:"databases,omitempty"`
}

// LoadDatabases returns the [databases.<alias>] entries keyed by lower-case
// alias. They apply whatever the source of the credentials (flag, env or
// project). Unlike LoadCredentials, a file that cannot be parsed is an error:
// ignoring it could resolve a name to a database nobody meant.
func LoadDatabases() (map[string]Database, error) {
	cfg, err := Load()
	if err != nil || cfg == nil {
		return nil, err
	}
	out := make(map[string]Database, len(cfg.Databases))
	for alias, db := range cfg.Databases {
		key := strings.ToLower(alias)
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("config: [databases.%s] is defined twice (aliases are case-insensitive)", key)
		}
		if db.Name == "" {
			return nil, fmt.Errorf("config: [databases.%s] needs a name, as printed by 'mbx databases list'", alias)
		}
		out[key] = db
	}
	return out, nil
}

// NoCredentialsError is returned when neither flag, environment nor config gives
// a URL and an API key.
type NoCredentialsError struct{}

func (e *NoCredentialsError) Error() string {
	return "METABASE_URL and METABASE_API_KEY required: set env vars or run 'mbx config add <name> --url <url> --api-key <key>'"
}

// Kind is a value of its own, because no request was made.
func (e *NoCredentialsError) Kind() string { return "auth_missing" }

// ExitCode is the same as for a rejected key.
func (e *NoCredentialsError) ExitCode() int { return 2 }

// InvalidURLSchemeError is a ValidateURLScheme failure: exit 3.
type InvalidURLSchemeError struct {
	msg string
}

func (e *InvalidURLSchemeError) Error() string { return e.msg }
func (e *InvalidURLSchemeError) Kind() string  { return "validation" }
func (e *InvalidURLSchemeError) ExitCode() int { return 3 }

// ValidateURLScheme accepts https:// for any host and http:// only for the local
// one, so that an API key never travels in clear. It covers every way a URL can
// reach the client: flag, environment, config file and `config add`.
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

// LoadCredentials resolves credentials per-field from flag > env > project > default_project.
func LoadCredentials(urlFlag, apiKeyFlag, projectFlag string) (*Credentials, error) {
	creds := &Credentials{}

	// A file that is there but cannot be read is an error, and so is a --project
	// that is not in it: falling back to the environment would use the
	// credentials of another account without a word.
	cfg, err := Load()
	if err != nil {
		if _, pathErr := Path(); pathErr == nil && !errors.Is(err, syscall.ENOTDIR) {
			return nil, err
		}
	}
	if cfg == nil && projectFlag != "" {
		return nil, fmt.Errorf("project %q not found: there is no config file", projectFlag)
	}

	var proj *Project
	if cfg != nil {
		name := projectFlag
		if name == "" {
			name = cfg.DefaultProject
		}
		if name != "" {
			if p, ok := cfg.Projects[name]; ok {
				proj = &p
			} else if projectFlag != "" {
				return nil, fmt.Errorf("project %q not found in config; available: %v", projectFlag, projectNames(cfg.Projects))
			}
		}
	}

	creds.URL = firstNonEmpty(urlFlag, os.Getenv(EnvURL), projectField(proj, func(p *Project) string { return p.URL }))
	creds.APIKey = firstNonEmpty(apiKeyFlag, os.Getenv(EnvAPIKey), projectField(proj, func(p *Project) string { return p.APIKey }))
	creds.WriteAPIKey = firstNonEmpty(os.Getenv(EnvWriteAPIKey), projectField(proj, func(p *Project) string { return p.WriteAPIKey }))

	creds.DefaultDB = ParseDatabaseRef(os.Getenv(EnvDefaultDB))
	if creds.DefaultDB == "" && proj != nil {
		creds.DefaultDB = proj.DefaultDB
	}
	if creds.DefaultDB == "" && cfg != nil {
		creds.DefaultDB = cfg.DefaultDB
	}

	if creds.URL == "" || creds.APIKey == "" {
		return nil, ErrNoCredentials
	}
	creds.URL = strings.TrimRight(creds.URL, "/")

	// Whatever the source of the URL.
	if err := ValidateURLScheme(creds.URL); err != nil {
		return nil, err
	}

	return creds, nil
}

// Load reads ~/.config/mbx/config.toml. Missing file returns (nil, nil).
func Load() (*Config, error) {
	path, err := Path()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, cliconfig.SafeParseError(err))
	}
	if cfg.Projects == nil {
		cfg.Projects = map[string]Project{}
	}
	return &cfg, nil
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
	return FilePath("config.toml")
}

// FilePath returns the path of a file in the mbx config directory:
// $XDG_CONFIG_HOME/mbx/<name> or ~/.config/mbx/<name>.
func FilePath(name string) (string, error) {
	if v := os.Getenv("XDG_CONFIG_HOME"); v != "" {
		return filepath.Join(v, "mbx", name), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "mbx", name), nil
}

// LoadPrivate decodes a hand-written TOML file from the mbx config directory
// into v — knowledge about a private database that must not be compiled in
// (gotchas.toml, alias-seeds.toml). A missing file is found=false,
// not an error. An unknown key is an error: a misspelled table name would
// otherwise read as an empty file.
func LoadPrivate(name string, v any) (path string, found bool, err error) {
	path, err = FilePath(name)
	if err != nil {
		return "", false, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, false, nil
	}
	if err != nil {
		return path, false, err
	}
	md, err := toml.Decode(string(data), v)
	if err != nil {
		return path, true, fmt.Errorf("parse %s: %w", path, cliconfig.SafeParseError(err))
	}
	if extra := md.Undecoded(); len(extra) > 0 {
		return path, true, fmt.Errorf("parse %s: unknown key %q", path, extra[0].String())
	}
	return path, true, nil
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

func projectField(p *Project, get func(*Project) string) string {
	if p == nil {
		return ""
	}
	return get(p)
}

func projectNames(m map[string]Project) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
