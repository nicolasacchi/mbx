package commands

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/output"
)

var (
	dashboardCreateName        string
	dashboardCreateDescription string
	dashboardCreateCollection  int
)

var dashboardsCmd = &cobra.Command{
	Use:   "dashboards",
	Short: "List, inspect, and create dashboards",
}

var dashboardsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all dashboards",
	RunE: func(cmd *cobra.Command, args []string) error {
		c, _, err := getClient()
		if err != nil {
			return err
		}
		resp, err := c.Get(ctxBg(), "/api/dashboard", nil)
		if err != nil {
			return err
		}
		// Some Metabase versions wrap in {"data":[...]} — unwrap if so.
		if data := gjson.GetBytes(resp, "data"); data.IsArray() {
			return output.PrintData("dashboards.list", []byte(data.Raw), jsonFlag, jqFlag)
		}
		return output.PrintData("dashboards.list", resp, jsonFlag, jqFlag)
	},
}

var dashboardsGetCmd = &cobra.Command{
	Use:   "get <id>",
	Short: "Get dashboard details by ID",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := validateID(args[0])
		if err != nil {
			return err
		}
		c, _, err := getClient()
		if err != nil {
			return err
		}
		resp, err := c.Get(ctxBg(), fmt.Sprintf("/api/dashboard/%d", id), nil)
		if err != nil {
			return err
		}
		return output.PrintData("dashboards.get", resp, jsonFlag, jqFlag)
	},
}

var dashboardsCardsCmd = &cobra.Command{
	Use:   "cards <id>",
	Short: "List cards on a dashboard",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := validateID(args[0])
		if err != nil {
			return err
		}
		c, _, err := getClient()
		if err != nil {
			return err
		}
		// Dashboard cards live on /api/dashboard/:id under .dashcards (or .ordered_cards on older).
		resp, err := c.Get(ctxBg(), fmt.Sprintf("/api/dashboard/%d", id), nil)
		if err != nil {
			return err
		}
		for _, key := range []string{"dashcards", "ordered_cards", "tabs"} {
			if v := gjson.GetBytes(resp, key); v.IsArray() {
				return output.PrintData("dashboards.cards", []byte(v.Raw), jsonFlag, jqFlag)
			}
		}
		return output.PrintData("dashboards.cards", resp, jsonFlag, jqFlag)
	},
}

var dashboardsRelatedCmd = &cobra.Command{
	Use:   "related <id>",
	Short: "Get related dashboards for a dashboard",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := validateID(args[0])
		if err != nil {
			return err
		}
		c, _, err := getClient()
		if err != nil {
			return err
		}
		resp, err := c.Get(ctxBg(), fmt.Sprintf("/api/dashboard/%d/related", id), nil)
		if err != nil {
			return err
		}
		return output.PrintData("dashboards.related", resp, jsonFlag, jqFlag)
	},
}

var dashboardsRevisionsCmd = &cobra.Command{
	Use:   "revisions <id>",
	Short: "Get revision history of a dashboard",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := validateID(args[0])
		if err != nil {
			return err
		}
		c, _, err := getClient()
		if err != nil {
			return err
		}
		resp, err := c.Get(ctxBg(), fmt.Sprintf("/api/dashboard/%d/revisions", id), nil)
		if err != nil {
			return err
		}
		return output.PrintData("dashboards.revisions", resp, jsonFlag, jqFlag)
	},
}

var dashboardsCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a new dashboard (requires --yes)",
	Long: `Creates an empty dashboard with the given name. Requires --yes
(or --confirm / MBX_CONFIRM=1) to guard against accidental writes from
agentic loops. --dry-run prints the would-be POST body without sending it.

Uses MBX_WRITE_API_KEY if set, otherwise falls back to METABASE_API_KEY.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(dashboardCreateName) == "" {
			return validationErrorf("--name is required")
		}
		c, _, err := getClient()
		if err != nil {
			return err
		}
		body := map[string]any{
			"name":        dashboardCreateName,
			"description": dashboardCreateDescription,
		}
		if dashboardCreateCollection > 0 {
			body["collection_id"] = dashboardCreateCollection
		}
		bodyJSON, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal dashboards create body: %w", err)
		}
		action := fmt.Sprintf("POST /api/dashboard with body %s", bodyJSON)
		if handled, err := gate(cmd, action); handled {
			return err
		}
		resp, err := c.PostWrite(ctxBg(), "/api/dashboard", body)
		if err != nil {
			return err
		}
		return output.PrintData("dashboards.create", resp, jsonFlag, jqFlag)
	},
}

var (
	addCardRowFlag   int
	addCardColFlag   int
	addCardSizeXFlag int
	addCardSizeYFlag int
	addCardTabFlag   int
)

// dashboardsAddCardCmd attaches an existing card to a dashboard. This is the
// dangerous one (W10b): PUT /api/dashboard/:id has FULL-REPLACEMENT
// semantics for the dashcards array — any dashcard the PUT body omits is
// DELETED. So this command is a mandatory read-modify-write: GET the
// dashboard first, hard-assert the response actually carries a dashcards
// key, pass every existing dashcard through VERBATIM (raw JSON round-trip —
// never decode/re-encode them, which would silently drop fields Metabase
// sent like parameter_mappings/series/action_id), append exactly one new
// dashcard, then PUT the whole thing back.
//
// The GET -> PUT sequence has no server-side locking, so two extra checks
// bracket the PUT: a second GET immediately before it (abort, no PUT, if the
// dashboard's structural fingerprint moved since the first GET — see
// dashboardFingerprint), and a post-write check that every pre-existing
// dashcard id is still in the PUT response (see missingDashcardIDs). They
// narrow the lost-update window and detect a loss; they don't make the
// write atomic.
var dashboardsAddCardCmd = &cobra.Command{
	Use:   "add-card <dashboard> <card>",
	Short: "Attach a card to a dashboard (requires --yes)",
	Long: `Attaches an existing card to a dashboard.

Metabase's PUT /api/dashboard/:id REPLACES the entire dashcard set — a PUT
body that only contains the new card would DELETE every existing card on the
dashboard. This command never constructs the dashcards array from scratch:
it GETs the dashboard first, hard-asserts the response has a "dashcards" key,
and passes every existing dashcard through byte-for-byte, appending only the
one new entry.

<dashboard> is a numeric dashboard id. <card> accepts a numeric card id or a
local alias (see 'mbx aliases list').

The new card goes on the tab named by --tab, or on the first tab if the
dashboard has tabs and --tab isn't given. Without --row it is placed below
every existing card on that tab (row = max(existing row + size_y) over that
tab's cards only, 0 for an empty tab; over all cards when the dashboard has
no tabs). --dry-run performs the GET (needed to compute the accurate
preview) but skips the PUT.

The read-modify-write is NOT atomic. To keep the window small, the command
reads the dashboard a second time immediately before the PUT and aborts
without writing anything if its cards or tabs changed since the first read
(compared by dashcard id/card/position/size/tab and by tab ids — not by view
counters or timestamps); re-run in that case. After the PUT it checks that
every card that was on the dashboard before is still in the response, and
fails, listing the missing dashcard ids, if one is gone: 'mbx dashboards
revisions <dashboard>' shows the history to recover from. A change that
lands in the short interval between the second read and the PUT is still
overwritten (last write wins, per Metabase's normal PUT semantics), so don't
run concurrent add-cards against the same dashboard.

Requires --yes (or --confirm / MBX_CONFIRM=1). Uses MBX_WRITE_API_KEY if
set, otherwise falls back to METABASE_API_KEY.`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		dashID, err := validateID(args[0])
		if err != nil {
			return err
		}
		cardID, _, err := resolveCardID(args[1])
		if err != nil {
			return err
		}

		c, _, err := getClient()
		if err != nil {
			return err
		}

		// Refuse before touching the network at all when this is a plain
		// refusal (no --yes/--confirm/MBX_CONFIRM, no --dry-run): the
		// mandatory GET below is this command's most expensive/riskiest
		// step, no reason to run it just to throw the result away.
		// --dry-run still needs the GET for an accurate preview (existing
		// dashcard count, the new dashcard's JSON), so it skips this early
		// check and falls through to the gate() call below the PUT body is
		// built — dryRunFlag being set there prints the detailed preview.
		if !dryRunFlag {
			if handled, err := gate(cmd, fmt.Sprintf("attach card %d to dashboard %d", cardID, dashID)); handled {
				return err
			}
		}

		// Mandatory read-first. Abort before any write if the GET fails or
		// the response doesn't carry a dashcards array at all — never fall
		// back to constructing one from scratch.
		resp, err := c.Get(ctxBg(), fmt.Sprintf("/api/dashboard/%d", dashID), nil)
		if err != nil {
			return fmt.Errorf("GET dashboard %d (aborting before any write): %w", dashID, err)
		}
		dashcardsResult := gjson.GetBytes(resp, "dashcards")
		if !dashcardsResult.Exists() || !dashcardsResult.IsArray() {
			return fmt.Errorf("dashboard %d response has no \"dashcards\" array — aborting to avoid a destructive PUT (Metabase's PUT /api/dashboard/:id replaces the entire dashcard set)", dashID)
		}
		existing := dashcardsResult.Array()

		// Raw JSON round-trip — every existing dashcard is carried through
		// byte-for-byte (parameter_mappings, series, visualization_settings,
		// action_id, whatever Metabase sent), never decoded into a typed
		// struct that could silently drop a field.
		existingRaw := make([]json.RawMessage, len(existing))
		existingIDs := make(map[int64]bool, len(existing))
		for i, dc := range existing {
			existingRaw[i] = json.RawMessage(dc.Raw)
			existingIDs[dc.Get("id").Int()] = true
		}

		tabsResult := gjson.GetBytes(resp, "tabs")
		var tabsRaw []json.RawMessage
		var tabIDs []int64
		if tabsResult.IsArray() {
			tabArr := tabsResult.Array()
			tabsRaw = make([]json.RawMessage, len(tabArr))
			for i, t := range tabArr {
				tabsRaw[i] = json.RawMessage(t.Raw)
				tabIDs = append(tabIDs, t.Get("id").Int())
			}
		}

		// Resolve the target tab BEFORE computing the row: auto-placement is
		// per tab ("below every existing card on its tab"), so it has to
		// know which tab the new card lands on.
		var targetTab int64
		hasTargetTab := false
		switch {
		case len(tabIDs) > 0 && cmd.Flags().Changed("tab"):
			for _, id := range tabIDs {
				if id == int64(addCardTabFlag) {
					targetTab, hasTargetTab = id, true
					break
				}
			}
			if !hasTargetTab {
				return fmt.Errorf("--tab %d not found on dashboard %d (existing tab ids: %v)", addCardTabFlag, dashID, tabIDs)
			}
		case len(tabIDs) > 0:
			targetTab, hasTargetTab = tabIDs[0], true
		case cmd.Flags().Changed("tab"):
			return fmt.Errorf("--tab %d given but dashboard %d has no tabs", addCardTabFlag, dashID)
		}

		row := addCardRowFlag
		if !cmd.Flags().Changed("row") {
			row = autoPlacementRow(existing, hasTargetTab, targetTab)
		}

		newDashcard := map[string]any{
			"id":                 -1,
			"card_id":            cardID,
			"row":                row,
			"col":                addCardColFlag,
			"size_x":             addCardSizeXFlag,
			"size_y":             addCardSizeYFlag,
			"parameter_mappings": []any{},
			"series":             []any{},
		}
		if hasTargetTab {
			newDashcard["dashboard_tab_id"] = targetTab
		}

		newDashcardJSON, err := json.Marshal(newDashcard)
		if err != nil {
			return fmt.Errorf("marshal new dashcard: %w", err)
		}

		allDashcards := make([]json.RawMessage, 0, len(existingRaw)+1)
		allDashcards = append(allDashcards, existingRaw...)
		allDashcards = append(allDashcards, newDashcardJSON)
		// Safety belt: the PUT body's dashcard count must be exactly
		// "everything GET returned, plus the one new card" — never less
		// (which would delete cards) and never more.
		if len(allDashcards) != len(existingRaw)+1 {
			return fmt.Errorf("internal error: built %d dashcards, expected %d — aborting before PUT", len(allDashcards), len(existingRaw)+1)
		}

		putBody := map[string]any{"dashcards": allDashcards}
		if tabsRaw != nil {
			putBody["tabs"] = tabsRaw
		}

		action := fmt.Sprintf("PUT /api/dashboard/%d — dashcards: %d existing + 1 new (total %d), tabs: %d passthrough — new dashcard: %s",
			dashID, len(existingRaw), len(allDashcards), len(tabsRaw), newDashcardJSON)
		if handled, err := gate(cmd, action); handled {
			return err
		}

		// Second read, immediately before the write: the PUT body above was
		// built from the first GET, so anything that changed on the
		// dashboard since then (a concurrent add-card, someone editing in
		// the Metabase UI) would be overwritten by it. Compare a structural
		// fingerprint — NOT the raw bytes, whose embedded card objects carry
		// view counters/timestamps that move when someone merely opens the
		// dashboard — and abort with no PUT on any difference. A failed
		// second GET, or one without a dashcards array, aborts too. The PUT
		// body itself still comes from the first GET, untouched.
		recheck, err := c.Get(ctxBg(), fmt.Sprintf("/api/dashboard/%d", dashID), nil)
		if err != nil {
			return fmt.Errorf("re-read dashboard %d before write (aborting, nothing was written): %w", dashID, err)
		}
		before, _ := dashboardFingerprint(resp)
		after, ok := dashboardFingerprint(recheck)
		if !ok {
			return fmt.Errorf("re-read of dashboard %d before write has no \"dashcards\" array — aborting, nothing was written", dashID)
		}
		if before != after {
			return fmt.Errorf("dashboard %d changed between read and write — nothing was written; re-run", dashID)
		}

		putResp, err := c.PutWrite(ctxBg(), fmt.Sprintf("/api/dashboard/%d", dashID), putBody)
		if err != nil {
			return err
		}

		// Post-write check: when the response carries the resulting
		// dashcards, every id that existed before must still be there. One
		// that isn't means this PUT (racing an edit inside the remaining
		// window, or a server that treated the body differently than
		// expected) removed a card — not a success, even though the PUT
		// returned 2xx. A response without a dashcards array can't be
		// checked and keeps the previous behaviour.
		if missing := missingDashcardIDs(putResp, existing); len(missing) > 0 {
			return fmt.Errorf("PUT /api/dashboard/%d was accepted, but %d dashcard(s) that were on the dashboard before the write are missing from the response (dashcard ids: %v) — cards may have been removed; do not re-run add-card, recover from the dashboard's revision history: mbx dashboards revisions %d",
				dashID, len(missing), missing, dashID)
		}

		newDashcardID := findNewDashcardID(putResp, cardID, existingIDs)
		if newDashcardID == 0 {
			// The PUT already succeeded by this point — this is a
			// reporting gap, not a failure, but it shouldn't pass silently:
			// the caller has no dashcard_id to reference in a follow-up.
			fmt.Fprintln(os.Stderr, "note: write succeeded; could not identify new dashcard id in response")
		}
		out := map[string]any{
			"dashboard_id": dashID,
			"card_id":      cardID,
			"row":          row,
			"col":          addCardColFlag,
			"size_x":       addCardSizeXFlag,
			"size_y":       addCardSizeYFlag,
			"dashcard_id":  newDashcardID,
		}
		outJSON, err := json.Marshal(out)
		if err != nil {
			return err
		}
		return output.PrintData("dashboards.add_card", outJSON, jsonFlag, jqFlag)
	},
}

// autoPlacementRow computes the default row for a new dashcard when --row
// isn't given: the first free row below every existing dashcard on the
// target tab, i.e. max(row + size_y) over the dashcards whose
// dashboard_tab_id is tab. Rows are per tab in Metabase's grid, so a tall
// card on another tab must not push the new one down. With onTab false (a
// dashboard without tabs) every dashcard counts. 0 for an empty tab or
// dashboard.
func autoPlacementRow(existing []gjson.Result, onTab bool, tab int64) int {
	max := 0
	for _, dc := range existing {
		if onTab {
			// A null/absent dashboard_tab_id is not "tab 0": such a
			// dashcard is on no tab and never counts toward one.
			tabID := dc.Get("dashboard_tab_id")
			if tabID.Type != gjson.Number || tabID.Int() != tab {
				continue
			}
		}
		if bottom := int(dc.Get("row").Int()) + int(dc.Get("size_y").Int()); bottom > max {
			max = bottom
		}
	}
	return max
}

// dashboardFingerprint reduces a GET /api/dashboard/:id response to the
// parts add-card's PUT would clobber if they changed underneath it: the
// ordered dashcards as (id, card_id, row, col, size_x, size_y,
// dashboard_tab_id) and the ordered tab ids. Everything else — notably the
// embedded card objects, whose view counters and last-used timestamps
// change when someone merely opens the dashboard — is deliberately left
// out, so two reads of an untouched dashboard always compare equal. Values
// are taken as their raw JSON tokens, so null, 0 and absent stay distinct.
// ok is false when the response has no dashcards array at all.
func dashboardFingerprint(resp []byte) (fp string, ok bool) {
	dashcards := gjson.GetBytes(resp, "dashcards")
	if !dashcards.IsArray() {
		return "", false
	}
	var b strings.Builder
	b.WriteString("dashcards:")
	for _, dc := range dashcards.Array() {
		b.WriteByte('(')
		for _, key := range []string{"id", "card_id", "row", "col", "size_x", "size_y", "dashboard_tab_id"} {
			b.WriteString(dc.Get(key).Raw)
			b.WriteByte(',')
		}
		b.WriteByte(')')
	}
	b.WriteString(";tabs:")
	for _, t := range gjson.GetBytes(resp, "tabs").Array() {
		b.WriteString(t.Get("id").Raw)
		b.WriteByte(',')
	}
	return b.String(), true
}

// missingDashcardIDs returns the ids of the pre-write dashcards that are
// absent from a PUT response's dashcards array, in their original order.
// nil when the response has no dashcards array (nothing to check against).
func missingDashcardIDs(putResp []byte, existing []gjson.Result) []int64 {
	after := gjson.GetBytes(putResp, "dashcards")
	if !after.IsArray() {
		return nil
	}
	present := make(map[int64]bool)
	for _, dc := range after.Array() {
		present[dc.Get("id").Int()] = true
	}
	var missing []int64
	for _, dc := range existing {
		if id := dc.Get("id").Int(); !present[id] {
			missing = append(missing, id)
		}
	}
	return missing
}

// findNewDashcardID locates the server-assigned id of the just-attached
// dashcard in a PUT response: the entry matching cardID whose id wasn't
// already present before the write. Returns 0 if it can't be found
// (best-effort — the write itself already succeeded by this point).
func findNewDashcardID(putResp []byte, cardID int, existingIDs map[int64]bool) int64 {
	for _, dc := range gjson.GetBytes(putResp, "dashcards").Array() {
		if int(dc.Get("card_id").Int()) != cardID {
			continue
		}
		if id := dc.Get("id").Int(); !existingIDs[id] {
			return id
		}
	}
	return 0
}

// dashboardsSubscriptionsCmd lists Metabase "pulses" (subscriptions) for a
// dashboard. GET /api/dashboard/:id/subscriptions does not exist — a prior
// research pass fabricated it; the real, if upstream-deprecated (Metabase
// v0.54 moved alerts to /api/notification; still served as of v0.58 —
// revisit at upgrade time), endpoint is the pulse namespace filtered by
// dashboard_id. Read-only, no confirm gate.
var dashboardsSubscriptionsCmd = &cobra.Command{
	Use:   "subscriptions <id>",
	Short: "List email/Slack subscriptions (pulses) for a dashboard",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := validateID(args[0])
		if err != nil {
			return err
		}
		c, _, err := getClient()
		if err != nil {
			return err
		}
		q := url.Values{}
		q.Set("dashboard_id", fmt.Sprintf("%d", id))
		resp, err := c.Get(ctxBg(), "/api/pulse", q)
		if err != nil {
			return err
		}
		return output.PrintData("dashboards.subscriptions", renderSubscriptions(resp), jsonFlag, jqFlag)
	},
}

type subscriptionOut struct {
	ID          int64        `json:"id"`
	Name        string       `json:"name"`
	DashboardID int64        `json:"dashboard_id"`
	Channels    []channelOut `json:"channels"`
}

type channelOut struct {
	ChannelType  string      `json:"channel_type"`
	Enabled      bool        `json:"enabled"`
	Schedule     scheduleOut `json:"schedule"`
	Recipients   []string    `json:"recipients,omitempty"`
	SlackChannel string      `json:"slack_channel,omitempty"`
}

type scheduleOut struct {
	Type  string `json:"type,omitempty"`
	Hour  *int64 `json:"hour,omitempty"`
	Day   string `json:"day,omitempty"`
	Frame string `json:"frame,omitempty"`
}

// renderSubscriptions reshapes GET /api/pulse's response into the
// subscriptionOut shape: schedule fields live on the channel (not the pulse
// root), and recipients vs. Slack channel are mutually exclusive per
// channel_type. An empty/absent pulse list renders as [], not null.
func renderSubscriptions(resp []byte) []byte {
	root := gjson.ParseBytes(resp)
	pulses := root.Array()
	if !root.IsArray() {
		if d := gjson.GetBytes(resp, "data"); d.IsArray() {
			pulses = d.Array()
		}
	}
	subs := make([]subscriptionOut, 0, len(pulses))
	for _, p := range pulses {
		sub := subscriptionOut{
			ID:          p.Get("id").Int(),
			Name:        p.Get("name").String(),
			DashboardID: p.Get("dashboard_id").Int(),
		}
		for _, ch := range p.Get("channels").Array() {
			chOut := channelOut{
				ChannelType: ch.Get("channel_type").String(),
				Enabled:     ch.Get("enabled").Bool(),
				Schedule: scheduleOut{
					Type:  ch.Get("schedule_type").String(),
					Day:   ch.Get("schedule_day").String(),
					Frame: ch.Get("schedule_frame").String(),
				},
			}
			if h := ch.Get("schedule_hour"); h.Exists() {
				hv := h.Int()
				chOut.Schedule.Hour = &hv
			}
			if chOut.ChannelType == "slack" {
				chOut.SlackChannel = ch.Get("details.channel").String()
			} else {
				for _, r := range ch.Get("recipients").Array() {
					if email := r.Get("email").String(); email != "" {
						chOut.Recipients = append(chOut.Recipients, email)
					}
				}
			}
			sub.Channels = append(sub.Channels, chOut)
		}
		subs = append(subs, sub)
	}
	b, err := json.Marshal(subs)
	if err != nil {
		return resp
	}
	return b
}

func init() {
	dashboardsCreateCmd.Flags().StringVar(&dashboardCreateName, "name", "", "Dashboard name (required)")
	dashboardsCreateCmd.Flags().StringVar(&dashboardCreateDescription, "description", "", "Optional description")
	dashboardsCreateCmd.Flags().IntVar(&dashboardCreateCollection, "collection-id", 0, "Optional parent collection ID")

	dashboardsAddCardCmd.Flags().IntVar(&addCardRowFlag, "row", 0, "Row position (default: auto-placed below the existing cards on the target tab)")
	dashboardsAddCardCmd.Flags().IntVar(&addCardColFlag, "col", 0, "Column position")
	dashboardsAddCardCmd.Flags().IntVar(&addCardSizeXFlag, "size-x", 4, "Card width in grid units")
	dashboardsAddCardCmd.Flags().IntVar(&addCardSizeYFlag, "size-y", 4, "Card height in grid units")
	dashboardsAddCardCmd.Flags().IntVar(&addCardTabFlag, "tab", 0, "Target tab id (default: first tab, if the dashboard has tabs)")

	dashboardsCmd.AddCommand(
		dashboardsListCmd, dashboardsGetCmd, dashboardsCardsCmd,
		dashboardsRelatedCmd, dashboardsRevisionsCmd, dashboardsCreateCmd,
		dashboardsAddCardCmd, dashboardsSubscriptionsCmd,
	)
}
