package commands

// W10b — `mbx dashboards add-card`, the dangerous one: PUT /api/dashboard/:id
// has full-replacement semantics for the dashcards array, so this command
// MUST read-modify-write. These tests pin the GET-before-PUT sequence, that
// every pre-existing dashcard survives byte-for-byte (including "exotic"
// fields like action_id/parameter_mappings a naive decode/re-encode would
// drop), tabs passthrough, the auto-placement formula (per target tab), and
// every abort path (missing dashcards key, 404, a body that isn't valid
// JSON, bad --tab) never reaching the PUT. They also pin what bounds the
// lost-update window: exactly one GET per run with the PUT body built from
// it, a PUT that is sent exactly once however it fails (with an error that
// says whether the write can have been applied), and the post-write check
// that no pre-existing dashcard id went missing.
//
// W12 — `mbx dashboards subscriptions`, read-only against GET /api/pulse.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/client"
)

// resetAddCardFlags restores addCardRowFlag/etc.'s values AND their pflag
// "Changed" state. RunE is called directly against the package-level
// dashboardsAddCardCmd across many tests (no fresh Command per test), so
// once a test does Flags().Set("row", ...) — which flips Changed=true
// permanently — a later test relying on "--row not given" would silently
// inherit it without this reset.
func resetAddCardFlags(t *testing.T) {
	t.Helper()
	origRow, origCol, origSX, origSY, origTab := addCardRowFlag, addCardColFlag, addCardSizeXFlag, addCardSizeYFlag, addCardTabFlag
	origYes, origDryRun := yesFlag, dryRunFlag
	rowFlag := dashboardsAddCardCmd.Flags().Lookup("row")
	tabFlag := dashboardsAddCardCmd.Flags().Lookup("tab")
	origRowChanged, origTabChanged := rowFlag.Changed, tabFlag.Changed
	t.Cleanup(func() {
		addCardRowFlag, addCardColFlag, addCardSizeXFlag, addCardSizeYFlag, addCardTabFlag = origRow, origCol, origSX, origSY, origTab
		yesFlag, dryRunFlag = origYes, origDryRun
		rowFlag.Changed, tabFlag.Changed = origRowChanged, origTabChanged
	})
}

func newDashboardServer(t *testing.T, existingDashcards, tabs string) (*httptest.Server, *[]string, *[]byte) {
	t.Helper()
	var calls []string
	var putBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/dashboard/42":
			body := `{"id":42,"dashcards":` + existingDashcards + `,"tabs":` + tabs + `}`
			_, _ = w.Write([]byte(body))
		case r.Method == http.MethodPut && r.URL.Path == "/api/dashboard/42":
			// io.ReadAll, not a single r.Body.Read(buf) — a single Read call
			// is not guaranteed to fill the buffer in one shot (same bug
			// class the HIGH review finding fixed in client.go's do()); a
			// short first read here would silently truncate putBody and
			// produce false negatives in the exotic-field-preservation
			// assertions below.
			buf, _ := io.ReadAll(r.Body)
			putBody = buf
			// Echo back a plausible post-write dashboard: existing cards
			// keep their ids, the new one (card_id from the request) gets a
			// server-assigned id.
			newCardID := gjson.GetBytes(buf, "dashcards.#(id=-1).card_id").Int()
			resp := map[string]any{
				"id": 42,
				"dashcards": append(jsonArrayWithoutNegID(gjson.GetBytes(buf, "dashcards")),
					map[string]any{"id": 999, "card_id": newCardID}),
			}
			respJSON, _ := json.Marshal(resp)
			_, _ = w.Write(respJSON)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls, &putBody
}

// jsonArrayWithoutNegID rebuilds the "existing" portion of a dashcards array
// (everything except the id:-1 placeholder) as plain maps, for constructing
// the mock PUT response.
func jsonArrayWithoutNegID(arr gjson.Result) []any {
	out := []any{}
	for _, dc := range arr.Array() {
		if dc.Get("id").Int() == -1 {
			continue
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(dc.Raw), &m)
		out = append(out, m)
	}
	return out
}

const twoExoticDashcards = `[
  {"id":10,"card_id":100,"row":0,"col":0,"size_x":4,"size_y":4,"action_id":7,"parameter_mappings":[{"parameter_id":"abc","card_id":100,"target":["dimension",["field",1,null]]}],"series":[{"id":5}]},
  {"id":11,"card_id":101,"row":4,"col":0,"size_x":4,"size_y":6,"action_id":9,"parameter_mappings":[{"parameter_id":"xyz","card_id":101,"target":["dimension",["field",2,null]]}],"series":[]}
]`

// TestDashboardsAddCard_GetThenPut_PreservesExoticFieldsAndAppendsOne pins
// the core read-modify-write contract: both pre-existing dashcards survive
// the round trip byte-for-byte (asserted via gjson deep-compare on their
// exotic fields — action_id, parameter_mappings — a naive decode/re-encode
// through a typed struct would silently drop), the new dashcard (id -1) is
// appended, tabs pass through unchanged, and the total count is exactly
// existing+1.
func TestDashboardsAddCard_GetThenPut_PreservesExoticFieldsAndAppendsOne(t *testing.T) {
	resetAddCardFlags(t)
	srv, calls, putBody := newDashboardServer(t, twoExoticDashcards, `[{"id":1,"name":"Tab 1"}]`)

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	yesFlag = true
	addCardSizeXFlag, addCardSizeYFlag = 4, 4
	captureStdout(t)

	if err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"}); err != nil {
		t.Fatalf("RunE: %v", err)
	}

	// Exactly one GET, then exactly one PUT: the body is built from the
	// single read that immediately precedes the write.
	want := []string{"GET /api/dashboard/42", "PUT /api/dashboard/42"}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Fatalf("expected exactly one GET then one PUT to /api/dashboard/42, got: %v", *calls)
	}

	body := *putBody
	dashcards := gjson.GetBytes(body, "dashcards").Array()
	if len(dashcards) != 3 {
		t.Fatalf("expected 3 dashcards in PUT body (2 existing + 1 new), got %d: %s", len(dashcards), body)
	}

	// Both pre-existing dashcards must be present with their exotic fields
	// intact (deep-compare, not just "the id is there").
	dc10 := gjson.GetBytes(body, `dashcards.#(id=10)`)
	if !dc10.Exists() {
		t.Fatal("existing dashcard id=10 missing from PUT body")
	}
	if dc10.Get("action_id").Int() != 7 {
		t.Errorf("dashcard 10 action_id = %d, want 7 (must survive verbatim)", dc10.Get("action_id").Int())
	}
	if dc10.Get("parameter_mappings.0.parameter_id").String() != "abc" {
		t.Errorf("dashcard 10 parameter_mappings not preserved: %s", dc10.Get("parameter_mappings").Raw)
	}

	dc11 := gjson.GetBytes(body, `dashcards.#(id=11)`)
	if !dc11.Exists() {
		t.Fatal("existing dashcard id=11 missing from PUT body")
	}
	if dc11.Get("action_id").Int() != 9 {
		t.Errorf("dashcard 11 action_id = %d, want 9 (must survive verbatim)", dc11.Get("action_id").Int())
	}
	if dc11.Get("parameter_mappings.0.parameter_id").String() != "xyz" {
		t.Errorf("dashcard 11 parameter_mappings not preserved: %s", dc11.Get("parameter_mappings").Raw)
	}

	newDC := gjson.GetBytes(body, `dashcards.#(id=-1)`)
	if !newDC.Exists() {
		t.Fatal("new dashcard (id=-1) missing from PUT body")
	}
	if newDC.Get("card_id").Int() != 102 {
		t.Errorf("new dashcard card_id = %d, want 102", newDC.Get("card_id").Int())
	}
	if newDC.Get("dashboard_tab_id").Int() != 1 {
		t.Errorf("new dashcard dashboard_tab_id = %d, want 1 (first tab)", newDC.Get("dashboard_tab_id").Int())
	}

	// Tabs pass through unchanged.
	tabs := gjson.GetBytes(body, "tabs").Array()
	if len(tabs) != 1 || tabs[0].Get("id").Int() != 1 || tabs[0].Get("name").String() != "Tab 1" {
		t.Errorf("tabs did not pass through unchanged: %s", gjson.GetBytes(body, "tabs").Raw)
	}
}

// TestDashboardsAddCard_PlainRefusal_ZeroNetworkCalls pins the LOW review
// reorder fix: a plain refusal (no --yes, no --dry-run) must be checked
// BEFORE the GET, not after — the mandatory read-modify-write is this
// command's most expensive/riskiest step, and a refusal already knows it's
// going to bail regardless of what the GET returns. --dry-run is the one
// case that still needs the GET (for an accurate preview) and is covered
// separately by TestDashboardsAddCard_DryRun_DoesGetButNotPut.
func TestDashboardsAddCard_PlainRefusal_ZeroNetworkCalls(t *testing.T) {
	resetAddCardFlags(t)
	srv, calls, _ := newDashboardServer(t, twoExoticDashcards, `[]`)

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	yesFlag, dryRunFlag = false, false

	err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"})
	if err == nil {
		t.Fatal("expected a refusal error without --yes")
	}
	if len(*calls) != 0 {
		t.Errorf("expected ZERO network calls on a plain refusal (not even the GET), got: %v", *calls)
	}
}

// TestDashboardsAddCard_AutoPlacement pins the auto-placement formula:
// existing rows [0(size_y 4), 4(size_y 6)] -> new row 10 (max(row+size_y)).
func TestDashboardsAddCard_AutoPlacement(t *testing.T) {
	resetAddCardFlags(t)
	srv, _, putBody := newDashboardServer(t, twoExoticDashcards, `[]`)

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	yesFlag = true
	addCardSizeXFlag, addCardSizeYFlag = 4, 4
	captureStdout(t)

	if err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"}); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	newDC := gjson.GetBytes(*putBody, `dashcards.#(id=-1)`)
	if got := newDC.Get("row").Int(); got != 10 {
		t.Errorf("auto-placed row = %d, want 10 (max(0+4, 4+6))", got)
	}
}

// TestDashboardsAddCard_ExplicitRowOverridesAutoPlacement pins that --row
// bypasses auto-placement entirely.
func TestDashboardsAddCard_ExplicitRowOverridesAutoPlacement(t *testing.T) {
	resetAddCardFlags(t)
	srv, _, putBody := newDashboardServer(t, twoExoticDashcards, `[]`)

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	yesFlag = true
	addCardSizeXFlag, addCardSizeYFlag = 4, 4
	if err := dashboardsAddCardCmd.Flags().Set("row", "2"); err != nil {
		t.Fatalf("Flags().Set(row): %v", err)
	}
	captureStdout(t)

	if err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"}); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	newDC := gjson.GetBytes(*putBody, `dashcards.#(id=-1)`)
	if got := newDC.Get("row").Int(); got != 2 {
		t.Errorf("explicit --row 2 = %d, want 2 (must not be overridden by auto-placement)", got)
	}
}

// TestDashboardsAddCard_GetFailure_NoPut pins the abort-before-any-write
// contract: a 404 on the GET must never reach the PUT.
func TestDashboardsAddCard_GetFailure_NoPut(t *testing.T) {
	resetAddCardFlags(t)
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	yesFlag = true
	if err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"}); err == nil {
		t.Fatal("expected an error when GET /api/dashboard/42 404s")
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "PUT") {
			t.Errorf("PUT must never be called after a failed GET, got calls: %v", calls)
		}
	}
}

// TestDashboardsAddCard_MissingDashcardsKey_NoPut pins the hard-assert: a
// GET response with no "dashcards" key at all must abort with a clear error
// before any PUT — never fall back to constructing the array from scratch.
func TestDashboardsAddCard_MissingDashcardsKey_NoPut(t *testing.T) {
	resetAddCardFlags(t)
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{"id":42,"name":"no dashcards key here"}`))
	}))
	defer srv.Close()

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	yesFlag = true
	err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"})
	if err == nil {
		t.Fatal("expected an error when the dashboard response has no dashcards key")
	}
	if !strings.Contains(err.Error(), "dashcards") {
		t.Errorf("expected the error to mention the missing dashcards key, got: %v", err)
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "PUT") {
			t.Errorf("PUT must never be called when dashcards key is missing, got calls: %v", calls)
		}
	}
}

// TestDashboardsAddCard_TruncatedGet_NoPut pins the HIGH review fix
// end-to-end through the add-card command: a GET response that's cleanly
// truncated at a JSON element boundary (Content-Length lies, connection
// drops mid-body) must abort the command — client.go's do() now fails
// loudly on a short read instead of silently returning
// (partialBody, nil), which would otherwise let a truncated-but-well-formed-
// looking dashcards array sail through the "dashcards key exists" assert
// and reach the PUT with data quietly missing.
func TestDashboardsAddCard_TruncatedGet_NoPut(t *testing.T) {
	resetAddCardFlags(t)
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("ResponseWriter does not support hijacking")
		}
		conn, bufrw, err := hj.Hijack()
		if err != nil {
			t.Fatalf("hijack: %v", err)
		}
		defer conn.Close()
		// A truncation that stops cleanly after a complete dashcard object
		// but before the array/object close — exactly the "looks valid,
		// isn't" shape the review flagged, not a garbled mid-token cut.
		body := `{"id":42,"dashcards":[{"id":10,"card_id":100,"row":0,"col":0,"size_x":4,"size_y":4}`
		fmt.Fprintf(bufrw, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body)+500, body)
		_ = bufrw.Flush()
	}))
	defer srv.Close()

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	yesFlag = true
	err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"})
	if err == nil {
		t.Fatal("expected an error when the GET response is truncated")
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "PUT") {
			t.Errorf("PUT must never be called after a truncated GET, got calls: %v", calls)
		}
	}
	if len(calls) != 1 || calls[0] != "GET /api/dashboard/42" {
		t.Errorf("expected exactly 1 GET and 0 PUT, got calls: %v", calls)
	}
}

// TestDashboardsAddCard_UnknownTab_NoPut pins that --tab pointing at a
// nonexistent tab id aborts with the list of real tab ids, no PUT.
func TestDashboardsAddCard_UnknownTab_NoPut(t *testing.T) {
	resetAddCardFlags(t)
	srv, calls, _ := newDashboardServer(t, `[]`, `[{"id":1,"name":"Tab 1"},{"id":2,"name":"Tab 2"}]`)

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	yesFlag = true
	if err := dashboardsAddCardCmd.Flags().Set("tab", "999"); err != nil {
		t.Fatalf("Flags().Set(tab): %v", err)
	}

	err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"})
	if err == nil {
		t.Fatal("expected an error for a nonexistent --tab id")
	}
	if !strings.Contains(err.Error(), "1") || !strings.Contains(err.Error(), "2") {
		t.Errorf("expected the error to list existing tab ids [1 2], got: %v", err)
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "PUT") {
			t.Errorf("PUT must never be called for an unknown --tab, got calls: %v", *calls)
		}
	}
	assertValidationError(t, err)
}

// TestDashboardsAddCard_TabOnTablessDashboard_NoPut pins the other --tab
// rejection: naming a tab on a dashboard that has none.
func TestDashboardsAddCard_TabOnTablessDashboard_NoPut(t *testing.T) {
	resetAddCardFlags(t)
	srv, calls, _ := newDashboardServer(t, twoExoticDashcards, `[]`)

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	yesFlag = true
	if err := dashboardsAddCardCmd.Flags().Set("tab", "1"); err != nil {
		t.Fatalf("Flags().Set(tab): %v", err)
	}

	err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"})
	if err == nil {
		t.Fatal("expected an error for --tab on a dashboard without tabs")
	}
	if !strings.Contains(err.Error(), "has no tabs") {
		t.Errorf("expected the error to say the dashboard has no tabs, got: %v", err)
	}
	if n := countPuts(*calls); n != 0 {
		t.Errorf("expected ZERO PUTs, got %d: %v", n, *calls)
	}
	assertValidationError(t, err)
}

// assertValidationError checks err is the typed validation error: kind
// "validation" in the envelope and exit code 3 (what main.go's ExitCode()
// probe reads), not the generic exit 1 of an untyped error.
func assertValidationError(t *testing.T, err error) {
	t.Helper()
	if kind := buildErrorEnvelope(err).Kind; kind != "validation" {
		t.Errorf("envelope kind = %q, want validation", kind)
	}
	var ec interface{ ExitCode() int }
	if !errors.As(err, &ec) || ec.ExitCode() != 3 {
		t.Errorf("want an error with ExitCode() 3, got %T: %v", err, err)
	}
}

// TestDashboardsAddCard_DryRun_DoesGetButNotPut pins --dry-run's contract
// for this command specifically: it DOES perform the GET (needed to build
// an accurate preview) but skips the PUT.
func TestDashboardsAddCard_DryRun_DoesGetButNotPut(t *testing.T) {
	resetAddCardFlags(t)
	srv, calls, _ := newDashboardServer(t, twoExoticDashcards, `[]`)

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	yesFlag, dryRunFlag = false, true
	defer func() { dryRunFlag = false }()
	addCardSizeXFlag, addCardSizeYFlag = 4, 4

	var buf bytes.Buffer
	dashboardsAddCardCmd.SetOut(&buf)
	defer dashboardsAddCardCmd.SetOut(nil)

	if err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"}); err != nil {
		t.Fatalf("RunE with --dry-run: %v", err)
	}
	if len(*calls) != 1 || (*calls)[0] != "GET /api/dashboard/42" {
		t.Errorf("expected exactly 1 GET and 0 PUT with --dry-run, got calls: %v", *calls)
	}
	out := buf.String()
	for _, want := range []string{"--dry-run", "PUT /api/dashboard/42", "2 existing", "1 new"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected dry-run preview to contain %q, got: %q", want, out)
		}
	}
}

// newScriptedDashboardServer serves GET /api/dashboard/42 from gets, one
// entry per GET in order (the last entry repeats once the script runs out),
// and answers the PUT with putResp(request body). Lets a test hand the
// command a GET body or a PUT response of its choosing, and show that a
// second GET — which would be answered differently — is never made.
func newScriptedDashboardServer(t *testing.T, gets []string, putResp func(body []byte) string) (*httptest.Server, *[]string, *[]byte) {
	t.Helper()
	var calls []string
	var putBody []byte
	getN := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/dashboard/42":
			i := getN
			if i >= len(gets) {
				i = len(gets) - 1
			}
			getN++
			_, _ = w.Write([]byte(gets[i]))
		case r.Method == http.MethodPut && r.URL.Path == "/api/dashboard/42":
			buf, _ := io.ReadAll(r.Body)
			putBody = buf
			_, _ = w.Write([]byte(putResp(buf)))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls, &putBody
}

// echoPutResponse is the well-behaved PUT response: every dashcard from the
// request body, with the id:-1 placeholder given a server-assigned id.
func echoPutResponse(body []byte) string {
	out := []any{}
	for _, dc := range gjson.GetBytes(body, "dashcards").Array() {
		var m map[string]any
		_ = json.Unmarshal([]byte(dc.Raw), &m)
		if dc.Get("id").Int() == -1 {
			m["id"] = 999
		}
		out = append(out, m)
	}
	b, _ := json.Marshal(map[string]any{"id": 42, "dashcards": out})
	return string(b)
}

func countPuts(calls []string) int {
	n := 0
	for _, c := range calls {
		if strings.HasPrefix(c, "PUT") {
			n++
		}
	}
	return n
}

// Tab 1's lowest card ends at row 4; tab 2's at row 12 (5+7).
const twoTabDashcards = `[
  {"id":10,"card_id":100,"row":0,"col":0,"size_x":4,"size_y":4,"dashboard_tab_id":1},
  {"id":11,"card_id":101,"row":0,"col":0,"size_x":4,"size_y":5,"dashboard_tab_id":2},
  {"id":12,"card_id":102,"row":5,"col":0,"size_x":4,"size_y":7,"dashboard_tab_id":2}
]`

const threeTabs = `[{"id":1,"name":"Tab 1"},{"id":2,"name":"Tab 2"},{"id":3,"name":"Tab 3"}]`

// TestDashboardsAddCard_AutoPlacement_PerTab pins that auto-placement only
// looks at the dashcards on the new card's own tab: rows are per tab, so a
// tall stack of cards on another tab must not push the new card down. The
// default (first) tab case is the one the old whole-dashboard max got wrong
// — it placed the card at row 12 on a tab whose content ends at row 4.
func TestDashboardsAddCard_AutoPlacement_PerTab(t *testing.T) {
	cases := []struct {
		name    string
		tab     string // "" = --tab not given
		wantTab int64
		wantRow int64
	}{
		{"default is the first tab", "", 1, 4},
		{"explicit second tab", "2", 2, 12},
		{"explicit empty tab", "3", 3, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetAddCardFlags(t)
			srv, _, putBody := newDashboardServer(t, twoTabDashcards, threeTabs)

			origURL, origKey := urlFlag, apiKeyFlag
			urlFlag, apiKeyFlag = srv.URL, "test-key"
			defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

			yesFlag = true
			addCardSizeXFlag, addCardSizeYFlag = 4, 4
			if tc.tab != "" {
				if err := dashboardsAddCardCmd.Flags().Set("tab", tc.tab); err != nil {
					t.Fatalf("Flags().Set(tab): %v", err)
				}
			}
			captureStdout(t)

			if err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "103"}); err != nil {
				t.Fatalf("RunE: %v", err)
			}
			newDC := gjson.GetBytes(*putBody, `dashcards.#(id=-1)`)
			if !newDC.Exists() {
				t.Fatalf("new dashcard (id=-1) missing from PUT body: %s", *putBody)
			}
			if got := newDC.Get("dashboard_tab_id").Int(); got != tc.wantTab {
				t.Errorf("dashboard_tab_id = %d, want %d", got, tc.wantTab)
			}
			if got := newDC.Get("row").Int(); got != tc.wantRow {
				t.Errorf("auto-placed row = %d, want %d (max(row+size_y) over tab %d only)", got, tc.wantRow, tc.wantTab)
			}
			if n := len(gjson.GetBytes(*putBody, "dashcards").Array()); n != 4 {
				t.Errorf("PUT body has %d dashcards, want 4 (3 existing across all tabs + 1 new)", n)
			}
		})
	}
}

// TestDashboardsAddCard_BodyBuiltFromTheOneRead pins that the PUT body comes
// from the single GET that precedes it — including the parts a structural
// comparison would never have looked at (parameter_mappings,
// visualization_settings, series, a tab's name). The server here would
// answer a second GET with different values for all of them; the command
// must never ask.
func TestDashboardsAddCard_BodyBuiltFromTheOneRead(t *testing.T) {
	resetAddCardFlags(t)
	const first = `{"id":42,"dashcards":[
	  {"id":10,"card_id":100,"row":0,"col":0,"size_x":4,"size_y":4,"dashboard_tab_id":1,
	   "parameter_mappings":[{"parameter_id":"fresh"}],"visualization_settings":{"card.title":"fresh"},"series":[{"id":5}]}
	],"tabs":[{"id":1,"name":"Fresh name"}]}`
	const later = `{"id":42,"dashcards":[
	  {"id":10,"card_id":100,"row":0,"col":0,"size_x":4,"size_y":4,"dashboard_tab_id":1,
	   "parameter_mappings":[{"parameter_id":"other"}],"visualization_settings":{"card.title":"other"},"series":[]}
	],"tabs":[{"id":1,"name":"Other name"}]}`
	srv, calls, putBody := newScriptedDashboardServer(t, []string{first, later}, echoPutResponse)

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	yesFlag = true
	addCardSizeXFlag, addCardSizeYFlag = 4, 4
	captureStdout(t)

	if err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"}); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if got := strings.Join(*calls, ", "); got != "GET /api/dashboard/42, PUT /api/dashboard/42" {
		t.Fatalf("expected exactly one GET then one PUT, got: %s", got)
	}
	dc10 := gjson.GetBytes(*putBody, `dashcards.#(id=10)`)
	for path, want := range map[string]string{
		"parameter_mappings.0.parameter_id":   "fresh",
		"visualization_settings.card\\.title": "fresh",
		"series.0.id":                         "5",
	} {
		if got := dc10.Get(path).String(); got != want {
			t.Errorf("PUT body dashcard 10 %s = %q, want %q (from the one read)", path, got, want)
		}
	}
	if got := gjson.GetBytes(*putBody, "tabs.0.name").String(); got != "Fresh name" {
		t.Errorf("PUT body tabs.0.name = %q, want %q (from the one read)", got, "Fresh name")
	}
}

// TestDashboardsAddCard_InvalidJSONGet_NoPut pins the json.Valid guard. gjson
// is lenient: from a complete HTTP 200 whose body stops at a dashcard
// boundary (a proxy body limit; nothing wrong at the transport level, so the
// client's short-read check cannot see it) it returns a dashcards array with
// just the cards that made it through, and the PUT built from that would
// delete the rest. Any body that does not parse as JSON must abort with zero
// PUTs.
func TestDashboardsAddCard_InvalidJSONGet_NoPut(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"cut after a complete dashcard", `{"id":42,"dashcards":[{"id":10,"card_id":100,"row":0,"col":0,"size_x":4,"size_y":4},`},
		{"cut after the dashcards array", `{"id":42,"dashcards":[{"id":10,"card_id":100,"row":0,"col":0,"size_x":4,"size_y":4}],"tabs":[`},
		{"cut inside a dashcard", `{"id":42,"dashcards":[{"id":10,"card_id":100,"row":0,"col":0},{"id":11,"card_`},
		{"trailing garbage", `{"id":42,"dashcards":[],"tabs":[]}<html>`},
		{"an HTML page", `<!DOCTYPE html><html><body>Sign in</body></html>`},
		{"empty body", ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetAddCardFlags(t)
			srv, calls, _ := newScriptedDashboardServer(t, []string{tc.body}, echoPutResponse)

			origURL, origKey := urlFlag, apiKeyFlag
			urlFlag, apiKeyFlag = srv.URL, "test-key"
			defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

			yesFlag = true
			addCardSizeXFlag, addCardSizeYFlag = 4, 4
			stop := captureStdout(t)

			err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"})
			if err == nil {
				t.Fatal("expected an error when the dashboard GET body is not valid JSON")
			}
			if !strings.Contains(err.Error(), "not valid JSON") || !strings.Contains(err.Error(), "aborting before any write") {
				t.Errorf("expected a clear invalid-JSON abort, got: %v", err)
			}
			if got := strings.Join(*calls, ", "); got != "GET /api/dashboard/42" {
				t.Errorf("expected exactly 1 GET and ZERO PUTs, got: %s", got)
			}
			if out := stop(); strings.TrimSpace(out) != "" {
				t.Errorf("an aborted add-card must not print a result, got: %q", out)
			}
		})
	}
}

// TestDashboardsAddCard_PutFailure_SentOnceAndSaysWhatStateToExpect pins the
// fix for the most severe add-card defect. The client used to treat PUT as
// idempotent and re-send the identical body after a backoff on 5xx,
// transport errors and 429 — a card someone added to the dashboard during
// the wait was not in that body, so the retried PUT deleted it, and the
// post-write check (which only knows the ids from the GET) passed: exit 0.
//
// Every failure mode must reach the server exactly once, and the error must
// say what the user can assume: a 4xx (429 included) was not applied and
// can be re-run; a 5xx or a transport error may have been applied, so the
// dashboard has to be checked first. The underlying error stays in the
// chain, so its kind and exit code survive.
func TestDashboardsAddCard_PutFailure_SentOnceAndSaysWhatStateToExpect(t *testing.T) {
	const notApplied = "the write was not applied"
	const maybeApplied = "the write may or may not have been applied"
	cases := []struct {
		name     string
		put      func(w http.ResponseWriter, r *http.Request)
		wantHint string
		wantKind string // "" = any transport kind (StatusCode 0)
		wantExit int
	}{
		{"502", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) }, maybeApplied, "server_error", 1},
		{"503", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }, maybeApplied, "server_error", 1},
		{"504", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusGatewayTimeout) }, maybeApplied, "server_error", 1},
		{"dropped connection", func(w http.ResponseWriter, r *http.Request) {
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			conn.Close()
		}, maybeApplied, "", 1},
		{"429", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		}, notApplied, "rate_limited", 5},
		{"400", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":{"dashcards":"invalid"}}`))
		}, notApplied, "client_error", 3},
		{"403", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) }, notApplied, "auth_failed", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetAddCardFlags(t)
			// Fast backoff: if the PUT were retried, the extra attempts
			// would show up in calls instead of stalling the test.
			defer client.SetRetryTuningForTests(3, time.Millisecond)()
			// Mutex-guarded: the dropped-connection handler closes the
			// socket itself, so nothing else orders its write to calls
			// before the test's read.
			var mu sync.Mutex
			var calls []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				calls = append(calls, r.Method+" "+r.URL.Path)
				mu.Unlock()
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(`{"id":42,"dashcards":` + twoExoticDashcards + `,"tabs":[]}`))
					return
				}
				_, _ = io.ReadAll(r.Body)
				tc.put(w, r)
			}))
			defer srv.Close()

			origURL, origKey := urlFlag, apiKeyFlag
			urlFlag, apiKeyFlag = srv.URL, "test-key"
			defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

			yesFlag = true
			addCardSizeXFlag, addCardSizeYFlag = 4, 4
			stop := captureStdout(t)

			err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"})
			if err == nil {
				t.Fatal("expected an error when the PUT fails")
			}
			mu.Lock()
			got := strings.Join(calls, ", ")
			mu.Unlock()
			if got != "GET /api/dashboard/42, PUT /api/dashboard/42" {
				t.Errorf("expected exactly one GET and exactly one PUT (never retried), got: %s", got)
			}
			if !strings.Contains(err.Error(), tc.wantHint) {
				t.Errorf("expected the error to say %q, got: %v", tc.wantHint, err)
			}
			if tc.wantHint == maybeApplied && !strings.Contains(err.Error(), "mbx dashboards cards 42") {
				t.Errorf("expected the error to point at 'mbx dashboards cards 42', got: %v", err)
			}

			// The underlying error is still in the chain.
			var apiErr *client.APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("want *client.APIError in the chain, got %T: %v", err, err)
			}
			env := buildErrorEnvelope(err)
			if tc.wantKind == "" {
				if apiErr.StatusCode != 0 {
					t.Errorf("StatusCode = %d, want 0 (transport error)", apiErr.StatusCode)
				}
			} else if env.Kind != tc.wantKind {
				t.Errorf("envelope kind = %q, want %q", env.Kind, tc.wantKind)
			}
			if !strings.Contains(env.Hint, tc.wantHint) {
				t.Errorf("envelope hint = %q, want it to say %q", env.Hint, tc.wantHint)
			}
			var ec interface{ ExitCode() int }
			if !errors.As(err, &ec) || ec.ExitCode() != tc.wantExit {
				t.Errorf("want ExitCode() %d, got %T: %v", tc.wantExit, err, err)
			}
			if out := stop(); strings.TrimSpace(out) != "" {
				t.Errorf("a failed add-card must not print a result, got: %q", out)
			}
		})
	}
}

// TestDashboardsAddCard_CardAddedDuringFailedPut_Survives replays the
// reproduced data-loss sequence end to end: GET -> [11]; PUT #1 -> 502;
// someone adds dashcard 99 in the Metabase UI; a second PUT carrying the
// original body would be applied, leaving [11, new] and deleting 99, with
// exit 0. With the PUT sent once, the fake Metabase never applies a body
// and dashcard 99 is still there.
func TestDashboardsAddCard_CardAddedDuringFailedPut_Survives(t *testing.T) {
	resetAddCardFlags(t)
	defer client.SetRetryTuningForTests(3, time.Millisecond)()
	dashcards := []string{`{"id":11,"card_id":101,"row":0,"col":0,"size_x":4,"size_y":4}`}
	puts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(`{"id":42,"dashcards":[` + strings.Join(dashcards, ",") + `],"tabs":[]}`))
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			puts++
			if puts == 1 {
				// The gateway gives up; meanwhile a UI user adds a card.
				dashcards = append(dashcards, `{"id":99,"card_id":555,"row":4,"col":0,"size_x":4,"size_y":4}`)
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			// Full-replacement semantics: whatever the body holds becomes
			// the dashboard.
			dashcards = dashcards[:0]
			for _, dc := range gjson.GetBytes(body, "dashcards").Array() {
				dashcards = append(dashcards, dc.Raw)
			}
			_, _ = w.Write([]byte(echoPutResponse(body)))
		}
	}))
	defer srv.Close()

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	yesFlag = true
	addCardSizeXFlag, addCardSizeYFlag = 4, 4
	captureStdout(t)

	if err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"}); err == nil {
		t.Fatal("expected an error: the PUT got a 502")
	}
	if puts != 1 {
		t.Errorf("PUT sent %d times, want exactly 1", puts)
	}
	if got := strings.Join(dashcards, ","); !strings.Contains(got, `"id":99`) || !strings.Contains(got, `"id":11`) {
		t.Errorf("dashcards 11 and 99 must both still be on the dashboard, got: [%s]", got)
	}
}

// TestDashboardsAddCard_ExistingIDMissingAfterPut_Errors pins the post-write
// check: a 2xx PUT whose response no longer contains a dashcard that was on
// the dashboard before is NOT a success — the command must fail, name the
// missing dashcard ids, and point at the revision history for recovery.
func TestDashboardsAddCard_ExistingIDMissingAfterPut_Errors(t *testing.T) {
	resetAddCardFlags(t)
	get := `{"id":42,"dashcards":` + twoExoticDashcards + `,"tabs":[]}`
	// The response keeps dashcard 10 and the new card, but 11 is gone.
	srv, calls, _ := newScriptedDashboardServer(t, []string{get}, func([]byte) string {
		return `{"id":42,"dashcards":[{"id":10,"card_id":100},{"id":999,"card_id":102}]}`
	})

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	yesFlag = true
	addCardSizeXFlag, addCardSizeYFlag = 4, 4
	stop := captureStdout(t)

	err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"})
	if err == nil {
		t.Fatal("expected an error when a pre-existing dashcard id is missing from the PUT response")
	}
	if n := countPuts(*calls); n != 1 {
		t.Fatalf("expected the PUT to have been sent once, got %d: %v", n, *calls)
	}
	for _, want := range []string{"dashcard ids: [11]", "mbx dashboards revisions 42"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("expected the error to contain %q, got: %v", want, err)
		}
	}
	if out := stop(); strings.TrimSpace(out) != "" {
		t.Errorf("a write that lost a dashcard must not print a success result, got: %q", out)
	}
}

// TestDashboardsAddCard_PutResponseWithoutDashcards_StillSucceeds pins that
// the post-write check only runs when there is something to check: a PUT
// response with no dashcards array keeps the previous behaviour — success,
// dashcard_id 0, and a stderr note that the new id couldn't be identified.
func TestDashboardsAddCard_PutResponseWithoutDashcards_StillSucceeds(t *testing.T) {
	resetAddCardFlags(t)
	get := `{"id":42,"dashcards":` + twoExoticDashcards + `,"tabs":[]}`
	srv, calls, _ := newScriptedDashboardServer(t, []string{get}, func([]byte) string {
		return `{"id":42,"name":"no dashcards in this response"}`
	})

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	yesFlag = true
	addCardSizeXFlag, addCardSizeYFlag = 4, 4
	stop := captureStdout(t)

	var runErr error
	stderr := captureStderr(t, func() {
		runErr = dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"})
	})
	if runErr != nil {
		t.Fatalf("RunE: %v", runErr)
	}
	if n := countPuts(*calls); n != 1 {
		t.Errorf("expected exactly 1 PUT, got %d: %v", n, *calls)
	}
	if !strings.Contains(stderr, "could not identify new dashcard id") {
		t.Errorf("expected the stderr note about the unidentified dashcard id, got: %q", stderr)
	}
	out := stop()
	if gjson.Get(out, "dashboard_id").Int() != 42 || gjson.Get(out, "card_id").Int() != 102 {
		t.Errorf("expected the normal success output, got: %q", out)
	}
	if gjson.Get(out, "dashcard_id").Int() != 0 {
		t.Errorf("expected dashcard_id 0 when the response has no dashcards, got: %q", out)
	}
}

// TestDashboardsSubscriptions_RendersScheduleAndRecipients pins §9's
// response shape end-to-end: schedule fields live on the channel (not the
// pulse root), email recipients render as a flat list.
func TestDashboardsSubscriptions_RendersScheduleAndRecipients(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/pulse" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("dashboard_id") != "42" {
			t.Errorf("expected dashboard_id=42 query param, got %q", r.URL.Query().Get("dashboard_id"))
		}
		_, _ = w.Write([]byte(`[{"id":10,"name":"Weekly ops","dashboard_id":42,
			"channels":[{"channel_type":"email","enabled":true,
				"schedule_type":"daily","schedule_hour":12,
				"recipients":[{"email":"reports@example.com"}]}]}]`))
	}))
	defer srv.Close()

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	stop := captureStdout(t)
	if err := dashboardsSubscriptionsCmd.RunE(dashboardsSubscriptionsCmd, []string{"42"}); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	body := stop()
	if gjson.Get(body, "0.name").String() != "Weekly ops" {
		t.Errorf("expected subscription name 'Weekly ops', got: %s", body)
	}
	if gjson.Get(body, "0.channels.0.schedule.type").String() != "daily" {
		t.Errorf("expected channel-level schedule.type=daily, got: %s", body)
	}
	if gjson.Get(body, "0.channels.0.schedule.hour").Int() != 12 {
		t.Errorf("expected channel-level schedule.hour=12, got: %s", body)
	}
	if gjson.Get(body, "0.channels.0.recipients.0").String() != "reports@example.com" {
		t.Errorf("expected recipient email, got: %s", body)
	}
}

// TestDashboardsSubscriptions_SlackChannel pins the Slack-channel shape:
// details.channel instead of recipients.
func TestDashboardsSubscriptions_SlackChannel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"id":11,"name":"Slack digest","dashboard_id":42,
			"channels":[{"channel_type":"slack","enabled":true,
				"schedule_type":"weekly","schedule_day":"mon",
				"details":{"channel":"#example-channel"}}]}]`))
	}))
	defer srv.Close()

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	stop := captureStdout(t)
	if err := dashboardsSubscriptionsCmd.RunE(dashboardsSubscriptionsCmd, []string{"42"}); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	body := stop()
	if gjson.Get(body, "0.channels.0.slack_channel").String() != "#example-channel" {
		t.Errorf("expected slack_channel=#example-channel, got: %s", body)
	}
	if gjson.Get(body, "0.channels.0.recipients").Exists() {
		t.Errorf("slack channel must not carry a recipients field, got: %s", body)
	}
}

// TestDashboardsSubscriptions_EmptyListExitsZero pins the empty case: no
// subscriptions -> empty JSON array, exit 0 (RunE returns nil).
func TestDashboardsSubscriptions_EmptyListExitsZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	stop := captureStdout(t)
	if err := dashboardsSubscriptionsCmd.RunE(dashboardsSubscriptionsCmd, []string{"42"}); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	body := strings.TrimSpace(stop())
	if body != "[]" {
		t.Errorf("expected an empty JSON array, got: %q", body)
	}
}

// TestDashboardsAddCard_NonJSONPutResponse_IsNotSuccess: a 2xx PUT response
// that is not JSON (a login/proxy page) must not be reported as a completed
// write — the post-write check cannot run on it.
func TestDashboardsAddCard_NonJSONPutResponse_IsNotSuccess(t *testing.T) {
	resetAddCardFlags(t)
	get := `{"id":42,"dashcards":[{"id":10,"card_id":100,"row":0,"col":0,"size_x":4,"size_y":4}],"tabs":[]}`
	srv, calls, _ := newScriptedDashboardServer(t, []string{get}, func([]byte) string {
		return `<!DOCTYPE html><html><body>Sign in</body></html>`
	})

	origURL, origKey := urlFlag, apiKeyFlag
	urlFlag, apiKeyFlag = srv.URL, "test-key"
	defer func() { urlFlag, apiKeyFlag = origURL, origKey }()

	yesFlag = true
	addCardSizeXFlag, addCardSizeYFlag = 4, 4
	stop := captureStdout(t)

	err := dashboardsAddCardCmd.RunE(dashboardsAddCardCmd, []string{"42", "102"})
	if err == nil {
		t.Fatal("expected an error when the PUT response is not JSON")
	}
	if env := buildErrorEnvelope(err); env.Kind != kindUnexpectedResponse || !strings.Contains(env.Hint, "dashboards cards 42") {
		t.Errorf("expected an unexpected_response envelope with a check-before-re-running hint, got %+v", env)
	}
	if got := strings.Join(*calls, ", "); got != "GET /api/dashboard/42, PUT /api/dashboard/42" {
		t.Errorf("expected one GET and one PUT, got: %s", got)
	}
	if out := stop(); strings.TrimSpace(out) != "" {
		t.Errorf("a failed add-card must not print a result, got: %q", out)
	}
}
