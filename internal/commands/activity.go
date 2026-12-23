package commands

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nicolasacchi/mbx/internal/client"
	"github.com/nicolasacchi/mbx/internal/config"
	"github.com/nicolasacchi/mbx/internal/output"
)

// activityDBAlias is the [databases.<alias>] entry of Metabase's own
// application database. It exists as a data source only where somebody added
// it, under an id that differs per instance.
const activityDBAlias = "internal"

var (
	activityLimitFlag int
	activitySinceFlag string
)

var activityCmd = &cobra.Command{
	Use:   "activity",
	Short: "Inspect Metabase query-execution history (from Metabase's application database)",
}

var activityRecentCmd = &cobra.Command{
	Use:   "recent",
	Short: "Recent query executions (who/what/how-fast — last N)",
	Long: `Returns recent query-execution events from table query_execution of
Metabase's own application database (Postgres). The /api/activity REST
endpoint was removed in newer Metabase versions.

This works only if the application database is itself a data source of your
instance ("mbx databases list"). Name it in config.toml:

  [databases.internal]
  name = "<its name in mbx databases list>"

or pass --database.

Joined to core_user for executor name, report_card for card name, and
metabase_database for database name.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		c, creds, err := getClient()
		if err != nil {
			return err
		}
		db, err := resolveActivityDB(c, creds)
		if err != nil {
			return err
		}
		where := []string{"qe.started_at IS NOT NULL"}
		if activitySinceFlag != "" {
			interval, err := sanitizeInterval(activitySinceFlag)
			if err != nil {
				return err
			}
			where = append(where, fmt.Sprintf("qe.started_at >= NOW() - INTERVAL '%s'", interval))
		}
		limit := activityLimitFlag
		if limit <= 0 {
			limit = 25
		}
		sql := fmt.Sprintf(`
			SELECT
			  qe.started_at,
			  qe.running_time,
			  qe.result_rows,
			  qe.context,
			  qe.error,
			  qe.cache_hit,
			  qe.card_id,
			  qe.dashboard_id,
			  qe.database_id,
			  COALESCE(c.name, '(ad-hoc)') AS card_name,
			  COALESCE(u.email, '(unknown)') AS executor_email,
			  COALESCE(d.name, '(unknown)') AS database_name
			FROM query_execution qe
			LEFT JOIN core_user u ON u.id = qe.executor_id
			LEFT JOIN report_card c ON c.id = qe.card_id
			LEFT JOIN metabase_database d ON d.id = qe.database_id
			WHERE %s
			ORDER BY qe.started_at DESC
			LIMIT %d`, strings.Join(where, " AND "), limit+1) // one more shows whether there are more

		body := map[string]any{
			"database": db,
			"type":     "native",
			"native":   map[string]any{"query": sql},
		}
		resp, err := c.PostQuery(ctxBg(), "/api/dataset", body)
		if err != nil {
			return err
		}
		if err := datasetBodyError(resp); err != nil {
			return fmt.Errorf("query error: %w", err)
		}
		return output.PrintData("activity.recent", simplifyQueryResponse(resp, rowLimit{
			rows: limit, more: "raise --limit or narrow --since", fromHost: "narrow --since"}), jsonFlag, jqFlag)
	},
}

// resolveActivityDB takes --database, or the configured alias. There is no
// default: the ordinary one never holds query_execution.
func resolveActivityDB(c *client.Client, creds *config.Credentials) (int, error) {
	value := databaseFlag
	if value == "" || value == "0" {
		configured, err := config.LoadDatabases()
		if err != nil {
			return 0, err
		}
		if _, ok := configured[activityDBAlias]; !ok {
			return 0, &validationError{msg: "activity reads Metabase's own application database, and none is configured: if 'mbx databases list' shows it, set its name as [databases." + activityDBAlias + "] in config.toml ('mbx config path') or pass --database; if it is not listed, this instance does not expose it and activity cannot work"}
		}
		value = activityDBAlias
	}
	id, _, err := resolveDBValue(c, creds, value)
	return id, err
}

// intervalRe admits the body of a Postgres INTERVAL literal: digits, letters and
// spaces ("24 hours", "7 days").
var intervalRe = regexp.MustCompile(`^[0-9a-zA-Z ]+$`)

// sanitizeInterval rejects anything else rather than stripping it: a query with
// characters removed still runs, but is not the one that was typed.
func sanitizeInterval(s string) (string, error) {
	if !intervalRe.MatchString(s) {
		return "", fmt.Errorf("invalid --since %q: must match %s (digits, letters, spaces only)", s, intervalRe.String())
	}
	return s, nil
}

func init() {
	activityRecentCmd.Flags().IntVar(&activityLimitFlag, "limit", 25, "Cap result count")
	activityRecentCmd.Flags().StringVar(&activitySinceFlag, "since", "", "Postgres INTERVAL string (e.g. '24 hours', '7 days')")
	activityCmd.AddCommand(activityRecentCmd)
}
