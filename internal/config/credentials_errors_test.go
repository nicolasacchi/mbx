package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// With usable credentials in the environment, a settings file that cannot be
// read and an unknown --project must still stop the command: going on would use
// the credentials of another account.
func TestLoadCredentialsReportsConfigProblems(t *testing.T) {
	tests := []struct {
		name, file, project, want string
	}{
		{name: "no file", want: ""},
		{name: "no file, project asked", project: "other", want: "no config file"},
		{name: "broken file", file: "[projects.main]\nkey = FAKEKEYabc\n", want: "TOML error on line 2"},
		{name: "broken file, project asked", file: "key = FAKEKEYabc\n", project: "other", want: "TOML error on line 1"},
		{name: "unknown project", file: "[projects.main]\n", project: "other", want: "\"other\" not found"},
		{name: "known project", file: "[projects.main]\n", project: "main", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			t.Setenv("METABASE_URL", "https://metabase.example.com")
			t.Setenv("METABASE_API_KEY", "from-env")
			if tt.file != "" {
				dir := filepath.Join(home, ".config", "mbx")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(tt.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := LoadCredentials("", "", tt.project)
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("error = %v, want it to contain %q", err, tt.want)
			case err != nil && strings.Contains(err.Error(), "FAKEKEY"):
				t.Fatalf("the error quotes the file: %v", err)
			}
		})
	}
}

// A home directory that cannot hold files (HOME=/dev/null in some containers)
// has no settings file: the environment is enough.
func TestLoadCredentialsWithoutAUsableHome(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", notADir)
	t.Setenv("USERPROFILE", notADir)
	t.Setenv("XDG_CONFIG_HOME", notADir)
	t.Setenv("METABASE_URL", "https://metabase.example.com")
	t.Setenv("METABASE_API_KEY", "from-env")
	if _, err := LoadCredentials("", "", ""); err != nil {
		t.Fatal(err)
	}
}
