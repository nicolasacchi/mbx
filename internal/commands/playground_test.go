package commands

// `mbx playground` — the URL hash must be what Metabase's frontend actually
// decodes: JSON.parse(b64hash_to_utf8(hash)), i.e. padded URL-safe base64 of
// the UTF-8 JSON of an unsaved card. These tests decode the printed hash the
// same way and check the SQL and database id survive the round trip.
// playgroundURL is pure, so no server is needed.

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// decodePlaygroundHash does what Metabase's b64hash_to_utf8 + JSON.parse do:
// map the URL-safe alphabet back ("-" -> "+", "_" -> "/"), standard-base64
// decode (padding required, as atob-era decoders expect), parse as JSON.
func decodePlaygroundHash(t *testing.T, u string) map[string]any {
	t.Helper()
	_, hash, ok := strings.Cut(u, "#")
	if !ok {
		t.Fatalf("URL has no hash fragment: %q", u)
	}
	std := strings.NewReplacer("-", "+", "_", "/").Replace(hash)
	raw, err := base64.StdEncoding.DecodeString(std)
	if err != nil {
		t.Fatalf("hash is not padded base64 (%v): %q", err, hash)
	}
	var card map[string]any
	if err := json.Unmarshal(raw, &card); err != nil {
		t.Fatalf("decoded hash is not JSON (%v): %q", err, raw)
	}
	return card
}

func TestPlaygroundURL_HashRoundTrips(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		db   int
	}{
		{"plain", "SELECT 1", 2},
		{"quotes and newlines", "SELECT \"name\", 'it''s'\nFROM `ordini`\r\n\tWHERE a <> b AND c >= 1 -- \\ backslash", 34},
		{"non-ASCII", "SELECT 'città', 'ñandú', '日本語', '😀' AS emoji", 2},
		// Characters Go's %q renders as \x00 / \a — Go string syntax, not
		// JSON: the old Sprintf(%q) payload broke JSON.parse on these.
		{"control characters", "SELECT '\x00\a\x7f' /*   */", 2},
		// With "plain" (8 bytes of SQL) these give three consecutive
		// payload lengths, i.e. every base64 padding width (0, 1, 2 "=").
		{"one byte longer", "SELECT 10", 2},
		{"two bytes longer", "SELECT 100", 2},
		{"empty", "", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := playgroundURL("https://metabase.example.com", tc.sql, tc.db)
			if err != nil {
				t.Fatalf("playgroundURL: %v", err)
			}
			const prefix = "https://metabase.example.com/question#"
			if !strings.HasPrefix(u, prefix) {
				t.Fatalf("URL = %q, want prefix %q", u, prefix)
			}
			hash := strings.TrimPrefix(u, prefix)
			if strings.ContainsAny(hash, "+/%{}\" \n") {
				t.Errorf("hash must be URL-safe base64 only, got: %q", hash)
			}
			if len(hash)%4 != 0 {
				t.Errorf("hash length %d is not a multiple of 4 — Metabase's encoder keeps the '=' padding: %q", len(hash), hash)
			}

			card := decodePlaygroundHash(t, u)
			dq, _ := card["dataset_query"].(map[string]any)
			native, _ := dq["native"].(map[string]any)
			if got, _ := native["query"].(string); got != tc.sql {
				t.Errorf("round-tripped SQL = %q, want %q", got, tc.sql)
			}
			if got, _ := dq["database"].(float64); int(got) != tc.db {
				t.Errorf("round-tripped database = %v, want %d", dq["database"], tc.db)
			}
			if dq["type"] != "native" {
				t.Errorf("dataset_query.type = %v, want native", dq["type"])
			}
			if tags, ok := native["template-tags"].(map[string]any); !ok || len(tags) != 0 {
				t.Errorf("native.template-tags = %v, want {}", native["template-tags"])
			}
			if card["display"] != "table" {
				t.Errorf("display = %v, want table", card["display"])
			}
			if vs, ok := card["visualization_settings"].(map[string]any); !ok || len(vs) != 0 {
				t.Errorf("visualization_settings = %v, want {}", card["visualization_settings"])
			}
		})
	}
}

// TestPlaygroundURL_ExactPayload pins the serialized card byte-for-byte (key
// names, nesting, order) for one simple input, so an accidental rename of a
// key Metabase reads ("template-tags", "dataset_query") can't hide behind
// the map-based round-trip above.
func TestPlaygroundURL_ExactPayload(t *testing.T) {
	u, err := playgroundURL("https://metabase.example.com", "SELECT a < b", 2)
	if err != nil {
		t.Fatalf("playgroundURL: %v", err)
	}
	_, hash, _ := strings.Cut(u, "#")
	raw, err := base64.URLEncoding.DecodeString(hash)
	if err != nil {
		t.Fatalf("hash is not padded base64url: %v", err)
	}
	want := `{"dataset_query":{"type":"native","native":{"query":"SELECT a < b","template-tags":{}},"database":2},"display":"table","visualization_settings":{}}`
	if string(raw) != want {
		t.Errorf("payload =\n  %s\nwant\n  %s", raw, want)
	}
}

// TestPlaygroundURL_URLSafeAlphabet pins the "+" -> "-" and "/" -> "_"
// substitution. Five consecutive ">" (resp. "?") always contain one
// 3-byte-aligned ">>>" ("???") group whatever precedes them, and those
// encode to "Pj4+" ("Pz8/") in standard base64 — so the standard-alphabet
// characters are guaranteed to be needed, and must not appear.
func TestPlaygroundURL_URLSafeAlphabet(t *testing.T) {
	const sql = "SELECT '>>>>>', '?????'"
	u, err := playgroundURL("https://metabase.example.com", sql, 2)
	if err != nil {
		t.Fatalf("playgroundURL: %v", err)
	}
	_, hash, _ := strings.Cut(u, "#")
	if strings.ContainsAny(hash, "+/") {
		t.Errorf("hash contains standard-alphabet '+' or '/': %q", hash)
	}
	for _, want := range []string{"Pj4-", "Pz8_"} {
		if !strings.Contains(hash, want) {
			t.Errorf("expected the URL-safe group %q in the hash, got: %q", want, hash)
		}
	}
	card := decodePlaygroundHash(t, u)
	dq, _ := card["dataset_query"].(map[string]any)
	native, _ := dq["native"].(map[string]any)
	if got, _ := native["query"].(string); got != sql {
		t.Errorf("round-tripped SQL = %q, want %q", got, sql)
	}
}

// TestPlaygroundURL_TrailingSlashBase pins that a base URL with a trailing
// slash doesn't produce "//question".
func TestPlaygroundURL_TrailingSlashBase(t *testing.T) {
	u, err := playgroundURL("http://localhost:3000/", "SELECT 1", 1)
	if err != nil {
		t.Fatalf("playgroundURL: %v", err)
	}
	if !strings.HasPrefix(u, "http://localhost:3000/question#") {
		t.Errorf("URL = %q, want it to start with http://localhost:3000/question#", u)
	}
}
