package commands

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

var playgroundCmd = &cobra.Command{
	Use:   "playground <SQL>",
	Short: "Print a Metabase native playground URL with the SQL pre-filled",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c, creds, err := getClient()
		if err != nil {
			return err
		}
		db, err := resolveDB(c, creds)
		if err != nil {
			return err
		}
		u, err := playgroundURL(creds.URL, args[0], db)
		if err != nil {
			return err
		}
		fmt.Println(u)
		return nil
	},
}

// playgroundCard is the ad-hoc ("unsaved question") card Metabase's
// frontend deserializes from the /question URL hash. Struct (not map) so the
// key order — and therefore the printed URL — is deterministic.
type playgroundCard struct {
	DatasetQuery          playgroundDatasetQuery `json:"dataset_query"`
	Display               string                 `json:"display"`
	VisualizationSettings struct{}               `json:"visualization_settings"`
}

type playgroundDatasetQuery struct {
	Type     string           `json:"type"`
	Native   playgroundNative `json:"native"`
	Database int              `json:"database"`
}

type playgroundNative struct {
	Query        string   `json:"query"`
	TemplateTags struct{} `json:"template-tags"`
}

// playgroundURL builds <base>/question#<hash> for an unsaved native query.
// Pure — no network, no globals.
//
// The hash is NOT a URL-escaped JSON string. Metabase's frontend reads it as
// JSON.parse(b64hash_to_utf8(hash)) (frontend/src/metabase/lib/card.js +
// encoding.js, checked against the 0.58 release branch), and the matching
// encoder is btoa(<UTF-8 bytes of the JSON>) with "+" -> "-" and "/" -> "_"
// and the "=" padding KEPT — i.e. Go's padded base64.URLEncoding, not
// RawURLEncoding. A percent-encoded hash fails that base64 decode and
// Metabase opens an empty question instead of the SQL.
//
// The JSON itself comes from encoding/json: fmt's %q produces Go string
// syntax, which is not JSON for every input (it emits \x00- and \a-style
// escapes, which JSON.parse rejects).
func playgroundURL(baseURL, sql string, databaseID int) (string, error) {
	card := playgroundCard{
		DatasetQuery: playgroundDatasetQuery{
			Type:     "native",
			Native:   playgroundNative{Query: sql},
			Database: databaseID,
		},
		Display: "table",
	}
	// Encoder with SetEscapeHTML(false) rather than json.Marshal: Marshal
	// rewrites <, > and & (all routine in SQL) as six-byte \u00XX escapes —
	// still valid JSON, but it needlessly lengthens the URL.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(card); err != nil {
		return "", fmt.Errorf("marshal playground card: %w", err)
	}
	payload := bytes.TrimRight(buf.Bytes(), "\n") // Encode appends a newline
	return strings.TrimRight(baseURL, "/") + "/question#" + base64.URLEncoding.EncodeToString(payload), nil
}
