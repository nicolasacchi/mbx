package commands

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"time"

	"github.com/spf13/cobra"
	"github.com/tidwall/gjson"
	"golang.org/x/sync/errgroup"

	"github.com/nicolasacchi/mbx/internal/aliases"
	"github.com/nicolasacchi/mbx/internal/client"
	"github.com/nicolasacchi/mbx/internal/config"
	"github.com/nicolasacchi/mbx/internal/output"
)

// Built-in seed names — saved questions the original deployment referenced
// most often. `mbx aliases sync` resolves them against the live API by name
// and records ID + database_id.
// Seeds are NOT card IDs — they're search queries used during sync. The
// resulting aliases.toml is user-editable.
//
// A project's [[alias_seeds]] in config.toml replace this list wholesale
// (see syncSeeds): an instance with its own saved questions lists its own
// seeds instead of inheriting these.
//
// "gmv-by-product" was removed from the seed list (W4): the card is broken
// in Metabase — it queries the now-dropped google_analytics_measures table
// and hard-fails live. Use `mbx ordini-kpi`'s gmv field
// instead. A pre-existing local aliases.toml may still carry a stale
// gmv-by-product entry from an earlier sync; re-running `mbx aliases sync`
// no longer re-seeds it, but doesn't remove it either — hand-edit
// aliases.toml to drop it.
var aliasSeeds = []aliasSeed{
	{Alias: "orders-by-product", Search: "Order Distributions per ProductType"},
	{Alias: "minsan-by-product", Search: "Minsan Distributions per ProductType"},
	{Alias: "funnel", Search: "Website Funnel Trend"},
	{Alias: "cr-desktop", Search: "CR Desktop"},
}

type aliasSeed struct {
	Alias  string
	Search string
}

// syncSeeds is the seed list `aliases sync` walks: the selected project's
// alias_seeds when it has any, else the built-in list.
func syncSeeds(creds *config.Credentials) []aliasSeed {
	if creds == nil || len(creds.AliasSeeds) == 0 {
		return aliasSeeds
	}
	seeds := make([]aliasSeed, 0, len(creds.AliasSeeds))
	for _, s := range creds.AliasSeeds {
		seeds = append(seeds, aliasSeed{Alias: s.Alias, Search: s.Search})
	}
	return seeds
}

// validateAliasName rejects an alias the store cannot file: it keys aliases
// by slug (lowercase, hyphenated), so a name with nothing sluggable in it
// ("---", "!!", " ") would land under the empty key — an entry no lookup can
// ever reach.
func validateAliasName(name string) error {
	if aliases.Slug(name) == "" {
		return validationErrorf("invalid alias %q: it needs at least one letter or digit (aliases are stored lowercase and hyphenated)", name)
	}
	return nil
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

// aliasesSetCmd registers alias -> card_id directly, without going through
// aliases sync's search-based resolution — no network call, local file
// write only. Exists mainly for the `cards create` recovery path (v0.4):
// when the card POST succeeds but the --alias registration step fails, the
// card already exists server-side, so `cards create` can't be safely
// retried (that would create a SECOND card); this command lets the operator
// register the alias for the already-created card by hand.
var aliasesSetCmd = &cobra.Command{
	Use:   "set <alias> --card-id <id>",
	Short: "Manually register a local alias for an existing card id",
	Long: `Writes alias -> card_id (+ optional --database-id/--name) directly
to ~/.config/mbx/aliases.toml, bypassing 'aliases sync's search-based
resolution. Useful when you already know the card id — most commonly to
recover from 'mbx cards create --alias' succeeding at the card POST but
failing to save the alias: the card already exists in Metabase at that
point, so re-running 'cards create' would create a duplicate; this command
registers the alias for the card that's already there.

--dry-run prints the alias -> card id mapping and the file it would be
written to, and leaves the file untouched.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if aliasesSetCardID <= 0 {
			return &validationError{msg: "--card-id is required and must be a positive integer"}
		}
		if err := validateAliasName(args[0]); err != nil {
			return err
		}
		store, err := aliases.Load()
		if err != nil {
			return err
		}
		path, _ := aliases.Path()
		// --dry-run covers local writes too, not just HTTP ones: this
		// command makes no request, so the client-level dry-run guard never
		// sees it — the aliases.toml write has to be skipped here.
		if dryRunFlag {
			replacing := ""
			if prev, ok := store.Find(args[0]); ok {
				replacing = fmt.Sprintf(" (replacing its current target, card %d)", prev.CardID)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "--dry-run: would write %s — alias %q -> card %d%s, no changes made\n",
				path, args[0], aliasesSetCardID, replacing)
			return nil
		}
		store.Set(aliases.Alias{
			Alias:      args[0],
			CardID:     aliasesSetCardID,
			DatabaseID: aliasesSetDatabaseID,
			Name:       aliasesSetName,
			UpdatedAt:  time.Now().UTC().Format(time.RFC3339),
		})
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
	Long: `Walks the seed list and resolves each seed to the current best-match
card via the Metabase /api/search?models=card endpoint. Writes the result to
~/.config/mbx/aliases.toml.

The seed list is the project's [[alias_seeds]] entries (alias + search) from
config.toml when it has any; otherwise the built-in list (orders-by-product,
minsan-by-product, funnel, cr-desktop).

Aliases not found in search are skipped with a stderr warning. Existing aliases
not in the seed list are preserved (you can hand-edit aliases.toml to add more).

A lookup that fails — a rejected key, an unreachable host, a server error —
is not a skip: the command fails with that error (non-zero exit) and
aliases.toml is left untouched, even if other seeds resolved.

--dry-run still runs the (read-only) searches and prints what each alias
would resolve to, but leaves aliases.toml untouched.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		c, creds, err := getClient()
		if err != nil {
			return err
		}
		store, err := aliases.Load()
		if err != nil {
			return err
		}

		now := time.Now().UTC().Format(time.RFC3339)
		seeds := syncSeeds(creds)

		// Parallelise the per-seed search + /api/card/:id lookup. Each seed
		// makes 2 sequential HTTP calls; with errgroup.SetLimit(5) all five
		// seeds resolve in ~2 RTT instead of ~10 RTT (B2 — saves 750 ms-4 s).
		//
		// Results are collected per seed and applied only after every lookup
		// came back: a lookup that FAILED (bad key, unreachable host, 5xx —
		// as opposed to a search that simply matched nothing) fails the whole
		// command, with nothing reported as updated and aliases.toml left
		// alone. It used to be swallowed into "0 updated, N skipped", exit 0,
		// and the file rewritten.
		g := new(errgroup.Group)
		g.SetLimit(5)
		resolved := make([]*aliases.Alias, len(seeds)) // nil = skipped
		for i, seed := range seeds {
			i, seed := i, seed
			if err := validateAliasName(seed.Alias); err != nil {
				fmt.Fprintf(os.Stderr, "aliases sync: skipping seed — %v\n", err)
				continue
			}
			g.Go(func() error {
				a, ok, err := resolveSeed(c, seed, now)
				if err != nil {
					return fmt.Errorf("aliases sync: %s: %w", seed.Alias, err)
				}
				if ok {
					resolved[i] = &a
				}
				return nil
			})
		}
		// The first lookup failure, type intact (%w), so its kind and exit
		// code reach the envelope and main.
		if err := g.Wait(); err != nil {
			return err
		}

		updated, skipped := 0, 0
		for _, a := range resolved {
			if a == nil {
				skipped++ // unusable alias name or no search match; warned above
				continue
			}
			updated++
			if dryRunFlag {
				// Preview only: the store is never saved under --dry-run,
				// so don't touch it either.
				current := " (new alias)"
				if prev, ok := store.Find(a.Alias); ok {
					current = fmt.Sprintf(" (currently card %d)", prev.CardID)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "--dry-run: would set alias %q → card %d (DB %d) %q%s\n",
					a.Alias, a.CardID, a.DatabaseID, a.Name, current)
				continue
			}
			store.Set(*a)
			fmt.Fprintf(os.Stderr, "aliases sync: %-22s → card %d (DB %d) %q\n",
				a.Alias, a.CardID, a.DatabaseID, a.Name)
		}

		path, _ := aliases.Path()
		// --dry-run covers local writes too: the searches above are
		// read-only GETs (the client lets those through), but the
		// aliases.toml write is not an HTTP request, so the client-level
		// dry-run guard can't stop it — skip it here.
		if dryRunFlag {
			fmt.Fprintf(cmd.OutOrStdout(), "--dry-run: would write %s — %d updated, %d skipped, no changes made\n", path, updated, skipped)
			return nil
		}
		store.UpdatedAt = now
		if err := aliases.Save(store); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "wrote %s — %d updated, %d skipped\n", path, updated, skipped)
		return nil
	},
}

// resolveSeed handles one alias seed: search Metabase for the card, then GET
// /api/card/:id for authoritative database_id/name. Safe to call concurrently.
//
// Three outcomes, and they must not be confused:
//   - (alias, true, nil): resolved.
//   - (_, false, nil): the search worked and matched nothing — a skip, with a
//     stderr warning. The seed just names no saved question on this instance.
//   - (_, false, err): a lookup failed (auth, network, timeout, 5xx). That is
//     not "no match": nothing was learned about the seed, and the caller fails
//     the command. err is the client's error, type intact.
//
// The one lookup failure that is tolerated is a 404 from /api/card/:id for a
// card the search just returned (a stale search index): the search hit's own
// database_id/name are used, with a warning.
func resolveSeed(c *client.Client, seed aliasSeed, now string) (aliases.Alias, bool, error) {
	q := url.Values{}
	q.Set("q", seed.Search)
	q.Set("models", "card")
	resp, err := c.Get(ctxBg(), "/api/search", q)
	if err != nil {
		return aliases.Alias{}, false, fmt.Errorf("search failed: %w", err)
	}
	items := gjson.GetBytes(resp, "data")
	if !items.IsArray() || len(items.Array()) == 0 {
		fmt.Fprintf(os.Stderr, "aliases sync: %s — no match for %q\n", seed.Alias, seed.Search)
		return aliases.Alias{}, false, nil
	}
	best := items.Array()[0]
	cardID := int(best.Get("id").Int())
	name := best.Get("name").String()
	dbID := int(best.Get("database_id").Int())
	// Search sometimes returns a stale database_id; /api/card/:id is authoritative.
	cardResp, cerr := c.Get(ctxBg(), fmt.Sprintf("/api/card/%d", cardID), nil)
	switch {
	case cerr == nil:
		if v := gjson.GetBytes(cardResp, "database_id").Int(); v > 0 {
			dbID = int(v)
		}
		if n := gjson.GetBytes(cardResp, "name").String(); n != "" {
			name = n
		}
	case isNotFound(cerr):
		fmt.Fprintf(os.Stderr, "aliases sync: %s — card %d was found by search but GET /api/card/%d answered 404; keeping the search result's database id and name\n",
			seed.Alias, cardID, cardID)
	default:
		return aliases.Alias{}, false, fmt.Errorf("card %d lookup failed: %w", cardID, cerr)
	}
	return aliases.Alias{
		Alias:      seed.Alias,
		CardID:     cardID,
		DatabaseID: dbID,
		Name:       name,
		UpdatedAt:  now,
	}, true, nil
}

func init() {
	aliasesSetCmd.Flags().IntVar(&aliasesSetCardID, "card-id", 0, "Card id (required)")
	aliasesSetCmd.Flags().IntVar(&aliasesSetDatabaseID, "database-id", 0, "Optional database id")
	aliasesSetCmd.Flags().StringVar(&aliasesSetName, "name", "", "Optional display name")

	aliasesCmd.AddCommand(aliasesListCmd, aliasesSyncCmd, aliasesSetCmd)
}
