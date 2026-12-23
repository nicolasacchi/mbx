package commands

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/tidwall/gjson"
	"golang.org/x/sync/errgroup"

	"github.com/nicolasacchi/mbx/internal/aliases"
	"github.com/nicolasacchi/mbx/internal/client"
	"github.com/nicolasacchi/mbx/internal/config"
	"github.com/nicolasacchi/mbx/internal/output"
)

const aliasSeedsFileName = "alias-seeds.toml"

// aliasSeedsExample is the entry format shown when no seeds are configured.
const aliasSeedsExample = `[[seeds]]
alias = "orders-by-status"
search = "Orders per status"`

// aliasSeed names a saved question by search query, NOT by card ID.
// `mbx aliases sync` resolves each seed against the live API and records ID +
// database_id in aliases.toml. Seeds live in their own file because sync
// rewrites aliases.toml, which would drop hand-written comments.
type aliasSeed struct {
	Alias  string `toml:"alias"`
	Search string `toml:"search"`
}

// loadAliasSeeds reads alias-seeds.toml and returns its path alongside the
// seeds. A missing file means no seeds, not an error.
func loadAliasSeeds() ([]aliasSeed, string, error) {
	var f struct {
		Seeds []aliasSeed `toml:"seeds"`
	}
	path, _, err := config.LoadPrivate(aliasSeedsFileName, &f)
	if err != nil {
		return nil, path, &validationError{msg: err.Error()}
	}
	for i, s := range f.Seeds {
		if s.Alias == "" || s.Search == "" {
			return nil, path, &validationError{msg: fmt.Sprintf("invalid %s: [[seeds]] entry %d needs alias and search", path, i+1)}
		}
	}
	return f.Seeds, path, nil
}

var aliasesCmd = &cobra.Command{
	Use:   "aliases",
	Short: "Manage card-name → ID aliases (~/.config/mbx/aliases.toml)",
}

var aliasesListCmd = &cobra.Command{
	Use:   "list",
	Short: "List configured aliases",
	RunE: func(cmd *cobra.Command, args []string) error {
		store, err := aliases.Load()
		if err != nil {
			return err
		}
		// Convert to JSON for output.PrintData
		all := store.All()
		raw, err := json.Marshal(all)
		if err != nil {
			return err
		}
		return output.PrintData("aliases.list", raw, jsonFlag, jqFlag)
	},
}

var (
	aliasesSetCardID     int
	aliasesSetDatabaseID int
	aliasesSetName       string
)

// aliasesSetCmd registers an alias for a known card id, without a request. It is
// also the way out when `cards create` made the card but could not save its
// alias: creating again would make a second card.
var aliasesSetCmd = &cobra.Command{
	Use:   "set <alias> --card-id <id>",
	Short: "Manually register a local alias for an existing card id",
	Long: `Writes alias -> card_id (+ optional --database-id/--name) directly
to ~/.config/mbx/aliases.toml, bypassing 'aliases sync's search-based
resolution. Useful when you already know the card id — most commonly to
recover from 'mbx cards create --alias' succeeding at the card POST but
failing to save the alias: the card already exists in Metabase at that
point, so re-running 'cards create' would create a duplicate; this command
registers the alias for the card that's already there.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if aliasesSetCardID <= 0 {
			return fmt.Errorf("--card-id is required and must be a positive integer")
		}
		store, err := aliases.Load()
		if err != nil {
			return err
		}
		store.Set(aliases.Alias{
			Alias:      args[0],
			CardID:     aliasesSetCardID,
			DatabaseID: aliasesSetDatabaseID,
			Name:       aliasesSetName,
			UpdatedAt:  time.Now().UTC().Format(time.RFC3339),
		})
		path, _ := aliases.Path()
		if dryRunFlag {
			fmt.Fprintf(os.Stderr, "dry-run: would write %s — alias %q -> card %d\n", path, args[0], aliasesSetCardID)
			return nil
		}
		if err := aliases.Save(store); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "wrote %s — alias %q -> card %d\n", path, args[0], aliasesSetCardID)
		return nil
	},
}

var aliasesSyncCmd = &cobra.Command{
	Use:   "sync",
	Short: "Refresh aliases from live Metabase /api/search",
	Long: `Walks the seed list in ~/.config/mbx/alias-seeds.toml and resolves each
seed to the current best-match card via the Metabase /api/search?models=card
endpoint. Writes the result to ~/.config/mbx/aliases.toml.

Seed format (search is the text to look for, usually the card's name):

` + aliasSeedsExample + `

Without seeds the command says so and changes nothing. Aliases not found in
search are skipped with a stderr warning. Existing aliases not in the seed list
are preserved (you can hand-edit aliases.toml to add more).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		seeds, seedsPath, err := loadAliasSeeds()
		if err != nil {
			return err
		}
		if len(seeds) == 0 {
			fmt.Fprintf(os.Stderr, "aliases sync: nothing to do — %s is missing or has no [[seeds]] entries.\nAdd one entry per saved question, then run 'mbx aliases sync' again:\n\n%s\n\nTo register one card by id instead: mbx aliases set <alias> --card-id <id>\n", seedsPath, aliasSeedsExample)
			return nil
		}
		c, _, err := getClient()
		if err != nil {
			return err
		}
		store, err := aliases.Load()
		if err != nil {
			return err
		}

		now := time.Now().UTC().Format(time.RFC3339)

		// Each seed takes two requests in sequence; the seeds run in parallel.
		g := new(errgroup.Group)
		g.SetLimit(5)
		var mu sync.Mutex
		var updated, skipped int
		for _, seed := range seeds {
			seed := seed
			g.Go(func() error {
				a, ok := resolveSeed(c, seed, now)
				mu.Lock()
				defer mu.Unlock()
				if !ok {
					skipped++
					return nil
				}
				store.Set(a)
				updated++
				fmt.Fprintf(os.Stderr, "aliases sync: %-22s → card %d (DB %d) %q\n",
					a.Alias, a.CardID, a.DatabaseID, a.Name)
				return nil
			})
		}
		_ = g.Wait()

		store.UpdatedAt = now
		path, _ := aliases.Path()
		if dryRunFlag {
			fmt.Fprintf(os.Stderr, "dry-run: would write %s — %d updated, %d skipped\n", path, updated, skipped)
			return nil
		}
		if err := aliases.Save(store); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "wrote %s — %d updated, %d skipped\n", path, updated, skipped)
		return nil
	},
}

// resolveSeed handles one alias seed: search Metabase for the card, then GET
// /api/card/:id for authoritative database_id/name. Returns (Alias, false) on
// any failure with a stderr warning. Safe to call concurrently.
func resolveSeed(c *client.Client, seed aliasSeed, now string) (aliases.Alias, bool) {
	q := url.Values{}
	q.Set("q", seed.Search)
	q.Set("models", "card")
	resp, err := c.Get(ctxBg(), "/api/search", q)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aliases sync: %s — search failed: %v\n", seed.Alias, err)
		return aliases.Alias{}, false
	}
	items := gjson.GetBytes(resp, "data")
	if !items.IsArray() || len(items.Array()) == 0 {
		fmt.Fprintf(os.Stderr, "aliases sync: %s — no match for %q\n", seed.Alias, seed.Search)
		return aliases.Alias{}, false
	}
	best := items.Array()[0]
	cardID := int(best.Get("id").Int())
	name := best.Get("name").String()
	dbID := int(best.Get("database_id").Int())
	// Search sometimes returns a stale database_id; /api/card/:id is authoritative.
	if cardResp, cerr := c.Get(ctxBg(), fmt.Sprintf("/api/card/%d", cardID), nil); cerr == nil {
		if v := gjson.GetBytes(cardResp, "database_id").Int(); v > 0 {
			dbID = int(v)
		}
		if n := gjson.GetBytes(cardResp, "name").String(); n != "" {
			name = n
		}
	}
	return aliases.Alias{
		Alias:      seed.Alias,
		CardID:     cardID,
		DatabaseID: dbID,
		Name:       name,
		UpdatedAt:  now,
	}, true
}

func init() {
	aliasesSetCmd.Flags().IntVar(&aliasesSetCardID, "card-id", 0, "Card id (required)")
	aliasesSetCmd.Flags().IntVar(&aliasesSetDatabaseID, "database-id", 0, "Optional database id")
	aliasesSetCmd.Flags().StringVar(&aliasesSetName, "name", "", "Optional display name")

	aliasesCmd.AddCommand(aliasesListCmd, aliasesSyncCmd, aliasesSetCmd)
}
