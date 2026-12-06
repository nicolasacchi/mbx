package commands

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nicolasacchi/mbx/internal/client"
	"github.com/nicolasacchi/mbx/internal/config"
	"github.com/nicolasacchi/mbx/internal/output"
)

var (
	activityLimitFlag int
	activitySinceFlag string
)

var activityCmd = &cobra.Command{
	Use:   "activity",
	Short: "Inspect Metabase query-execution history (via Metabase's application database)",
}

var activityRecentCmd = &cobra.Command{
	Use:   "recent",
	Short: "Recent query executions (who/what/how-fast — last N)",
	Long: `Returns recent query-execution events from Metabase's own application
database (Postgres) — table query_execution. The /api/activity REST endpoint
was removed in newer Metabase versions; querying the application database
directly is more reliable and the same data. This only works when your
instance exposes that database as a Metabase data source.

Which database that is, first match wins:
  1. --database <id|alias>
  2. audit_db in the project block of config.toml, or MBX_AUDIT_DB
  3. the live "internal" alias (a Postgres database named
     "Metabase Internal DB", unless the project's db_aliases redefine it)

Joined to core_user for executor name, report_card for card name, and
metabase_database for database name.

Useful for a daily changelog: "what queries ran today, by whom".`,
	RunE: func(cmd *cobra.Command, args []string) error {
		c, creds, err := getClient()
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
			LIMIT %d`, strings.Join(where, " AND "), limit)

		// Resolved last: everything above is local validation, this may
		// need the live database listing.
		audit, err := resolveAuditDB(c, creds, databaseFlag)
		if err != nil {
			return err
		}
		echoResolvedDB(audit.ID, audit.Name)

		resp, err := runDataset(ctxBg(), c, audit.ID, sql, 0)
		if err != nil {
			return err
		}
		return output.PrintData("activity.recent", simplifyQueryResponse(resp, 0), jsonFlag, jqFlag)
	},
}

// resolveAuditDB picks the database `activity recent` queries — Metabase's
// application database exposed as a data source. There is no built-in id
// for it (it differs per instance), so, first match wins:
//
//  1. an explicitly passed --database (raw; the normal resolveDB plumbing —
//     numeric id or named alias). "" and the legacy "0" mean "not passed".
//  2. creds.AuditDB — the project's audit_db, or MBX_AUDIT_DB.
//  3. the live "internal" alias.
//
// When none resolves, the error says how to set it. A failure to fetch the
// live listing for step 3 is returned as is (a network problem must not be
// reported as a configuration one).
func resolveAuditDB(c *client.Client, creds *config.Credentials, raw string) (dbEntry, error) {
	if raw != "" && raw != "0" {
		return resolveDBEntry(c, creds, raw)
	}
	if creds.AuditDB > 0 {
		return dbEntry{ID: creds.AuditDB}, nil
	}
	entry, err := resolveDBAliasLive(c, creds, "internal")
	if err == nil {
		return entry, nil
	}
	var ve *validationError
	if !errors.As(err, &ve) {
		return dbEntry{}, err
	}
	return dbEntry{}, validationErrorf("cannot tell which database holds Metabase's query-execution history: no audit database is configured and the live \"internal\" alias did not resolve (%v) — set audit_db in the project block of config.toml, export %s=<id>, or pass --database <id>",
		err, config.EnvAuditDB)
}

// intervalRe is the allowlist for a Postgres INTERVAL literal's body: digits,
// letters, and single spaces (e.g. "24 hours", "7 days") — matches every
// real --since value documented for this command and rejects everything
// else outright (W14).
var intervalRe = regexp.MustCompile(`^[0-9a-zA-Z ]+$`)

// sanitizeInterval validates a --since value against the INTERVAL-literal
// allowlist before it's spliced into the SQL, returning it unchanged on
// success or an error otherwise (W14 — allowlist regex, reject not strip).
// Replaces the pre-W14 version, which STRIPPED disallowed characters
// (quotes, semicolons, tabs, …) instead of rejecting the input — silently
// re-shaping "1; DROP" into "1 DROP" is a query that still runs, just not
// the one the caller typed; rejecting it surfaces the mistake instead.
func sanitizeInterval(s string) (string, error) {
	if !intervalRe.MatchString(s) {
		return "", validationErrorf("invalid --since %q: must match %s (digits, letters, spaces only)", s, intervalRe.String())
	}
	return s, nil
}

func init() {
	activityRecentCmd.Flags().IntVar(&activityLimitFlag, "limit", 25, "Cap result count")
	activityRecentCmd.Flags().StringVar(&activitySinceFlag, "since", "", "Postgres INTERVAL string (e.g. '24 hours', '7 days')")
	activityCmd.AddCommand(activityRecentCmd)
}
