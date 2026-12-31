package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/moosequest/console/internal/app"
	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/core"
)

const sessionsUsage = `Manage stored agent sessions.

Usage:
  console sessions prune [--older-than 30d] [--dry-run]
  console sessions rollup [--day YYYY-MM-DD]

prune rolls every day that is inside or leaving the retention window up into
the daily rollups, then deletes sessions older than the window. With no flag it
uses CONSOLE_SESSION_RETENTION_DAYS (default 30). --older-than overrides the
window for this run (whole days, at least 1d). --dry-run counts the days that
would be rolled up and the rows that would be deleted and writes nothing, not
even rollups. A session counts toward the local day of its last event, in the
process time zone (TZ). Output is counts only.

rollup recomputes the open days (or one open day) without deleting anything,
for inspection and backfill. It refuses a day that is already finalized.

Both commands fail on a storage backend without session support.
`

func (c *cli) cmdSessions(args []string, cfg config.Config) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(sessionsUsage)
		return nil
	}
	if args[0] != "prune" && args[0] != "rollup" {
		return usagef("unknown sessions subcommand %q (run \"console sessions help\")", args[0])
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	open := func() (*app.App, error) { return app.New(ctx, cfg, c.appOpts()...) }
	if args[0] == "rollup" {
		return sessionsRollup(ctx, args[1:], os.Stdout, open, time.Now, time.Local)
	}
	return sessionsPrune(ctx, args[1:], os.Stdout, open, time.Now, time.Local)
}

// sessionsPrune implements `console sessions prune`. open is only called after
// the arguments validate.
func sessionsPrune(ctx context.Context, args []string, out io.Writer, open func() (*app.App, error), now func() time.Time, loc *time.Location) error {
	fs := newFlagSet("sessions prune")
	olderS := fs.String("older-than", "", "keep this many whole days of sessions, e.g. 30d")
	dry := fs.Bool("dry-run", false, "count what would be rolled up and deleted; write nothing")
	help, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if help {
		fmt.Fprint(out, sessionsUsage)
		return nil
	}
	if fs.NArg() != 0 {
		return usagef("usage: console sessions prune [--older-than 30d] [--dry-run]")
	}
	opts := app.SessionMaintainOptions{DryRun: *dry}
	if *olderS != "" {
		d, err := parseDuration(*olderS)
		if err != nil {
			return usagef("%v", err)
		}
		const day = 24 * time.Hour
		if d < day || d%day != 0 || d > config.MaxSessionRetentionDays*day {
			return usagef("--older-than must be a whole number of days between 1d and %dd", config.MaxSessionRetentionDays)
		}
		opts.Days = int(d / day)
	}
	a, err := open()
	if err != nil {
		return err
	}
	defer a.Close()
	if a.SessionRetention == nil {
		return app.ErrSessionRetentionUnavailable
	}
	res, err := a.MaintainSessionsAt(ctx, now(), loc, opts)
	if err != nil {
		return err
	}
	if *dry {
		fmt.Fprintf(out, "Dry run: %d day(s) would be rolled up, %d session row(s) would be deleted, %d rollup row(s) past the rollup window would be deleted. Nothing was written.\n",
			res.DaysRolled, res.RowsDeleted, res.RollupRowsDeleted)
		return nil
	}
	fmt.Fprintf(out, "Rolled up %d day(s), deleted %d session row(s) in %d batch(es), deleted %d rollup row(s) past the rollup window.\n",
		res.DaysRolled, res.RowsDeleted, res.Batches, res.RollupRowsDeleted)
	return nil
}

// sessionsRollup implements `console sessions rollup`.
func sessionsRollup(ctx context.Context, args []string, out io.Writer, open func() (*app.App, error), now func() time.Time, loc *time.Location) error {
	fs := newFlagSet("sessions rollup")
	day := fs.String("day", "", "recompute only this open day (YYYY-MM-DD, process time zone)")
	help, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if help {
		fmt.Fprint(out, sessionsUsage)
		return nil
	}
	if fs.NArg() != 0 {
		return usagef("usage: console sessions rollup [--day YYYY-MM-DD]")
	}
	if *day != "" {
		if _, _, err := core.DayBounds(*day, loc); err != nil {
			return usagef("--day: %v", err)
		}
	}
	a, err := open()
	if err != nil {
		return err
	}
	defer a.Close()
	if a.SessionRetention == nil {
		return app.ErrSessionRetentionUnavailable
	}
	days, rows, err := a.RollupSessions(ctx, now(), loc, *day)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Rolled up %d open day(s), %d rollup row(s) written.\n", days, rows)
	return nil
}
