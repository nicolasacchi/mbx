package commands

import (
	"os"
	"testing"
)

// TestMain keeps the developer's own config, credentials and agent mode out of
// every test in this package.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "mbx-test-")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("XDG_CONFIG_HOME", dir)
	for _, name := range []string{"METABASE_URL", "METABASE_API_KEY", "MBX_WRITE_API_KEY", "MBX_DEFAULT_DB", "MBX_CONFIRM", "MBX_AGENT_MODE", "CLAUDECODE"} {
		_ = os.Unsetenv(name)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// TestSanitizeTableName: Anything but a plain identifier is refused, not
// stripped.
func TestSanitizeTableName(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"orders", "orders", false},
		{"product_status_history", "product_status_history", false},
		{"orders; DROP TABLE x", "", true}, // ';' and space reject
		{`o'rders`, "", true},              // single quote rejected
		{`o\rders`, "", true},              // backslash rejected
		{`a';\b`, "", true},
		{"1orders", "", true}, // leading digit rejected
		{"", "", true},
		{"orders--comment", "", true}, // SQL comment marker rejected
	}
	for _, tc := range cases {
		got, err := sanitizeTableName(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("sanitizeTableName(%q) err=%v, wantErr=%v", tc.in, err, tc.wantErr)
		}
		if got != tc.want {
			t.Errorf("sanitizeTableName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestSanitizeInterval: Anything but digits, letters and spaces is refused, not
// stripped.
func TestSanitizeInterval(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"24 hours", "24 hours", false},
		{"7 days", "7 days", false},
		{"1; DROP", "", true},           // ';' rejected
		{"30'min", "", true},            // quote rejected
		{"5\tdays\n", "", true},         // tab/newline rejected
		{"INTERVAL '7 days'", "", true}, // quote rejected
		{"", "", true},
	}
	for _, tc := range cases {
		got, err := sanitizeInterval(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("sanitizeInterval(%q) err=%v, wantErr=%v", tc.in, err, tc.wantErr)
		}
		if got != tc.want {
			t.Errorf("sanitizeInterval(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
