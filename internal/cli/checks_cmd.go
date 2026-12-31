package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/moosequest/console/internal/app"
	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/store"
)

const checksUsage = `Manage stored check history.

Usage:
  console checks prune [--older-than 30d] [--max-rows N] [--dry-run]

prune deletes check rows by age and/or beyond the newest N per component.
Each component's latest check is never deleted. With no flags it uses
CONSOLE_CHECK_RETENTION_DAYS (default 30) and CONSOLE_CHECK_MAX_ROWS_PER_COMPONENT;
with either flag only the rules you pass apply. --dry-run counts the rows that
would be deleted and deletes nothing. Output is counts only.
`

func (c *cli) cmdChecks(args []string, cfg config.Config) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(checksUsage)
		return nil
	}
	if args[0] != "prune" {
		return usagef("unknown checks subcommand %q (run \"console checks help\")", args[0])
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	return checksPrune(ctx, args[1:], os.Stdout, cfg, func() (*app.App, error) {
		return app.New(ctx, cfg, c.appOpts()...)
	}, time.Now)
}

// checksPrune implements `console checks prune`. open is only called after
// the arguments validate.
func checksPrune(ctx context.Context, args []string, out io.Writer, cfg config.Config, open func() (*app.App, error), now func() time.Time) error {
	fs := newFlagSet("checks prune")
	olderS := fs.String("older-than", "", "delete checks older than this, e.g. 30d")
	maxRows := fs.Int("max-rows", 0, "keep only the newest N checks per component")
	dry := fs.Bool("dry-run", false, "count what would be deleted; delete nothing")
	help, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if help {
		fmt.Fprint(out, checksUsage)
		return nil
	}
	if fs.NArg() != 0 {
		return usagef("usage: console checks prune [--older-than 30d] [--max-rows N] [--dry-run]")
	}
	var opts store.PruneOptions
	if *olderS == "" && *maxRows == 0 {
		days := cfg.CheckRetentionDays
		if days <= 0 && cfg.CheckMaxRowsPerComponent <= 0 {
			return usagef("check retention is 0 (keep forever), so there is no default: pass --older-than <duration> or --max-rows <n>")
		}
		if days > 0 {
			opts.Before = now().UTC().Add(-cfg.CheckRetention())
		}
		opts.MaxPerComponent = cfg.CheckMaxRowsPerComponent
	} else {
		if *olderS != "" {
			d, err := parseDuration(*olderS)
			if err != nil {
				return usagef("%v", err)
			}
			if d <= 0 {
				return usagef("--older-than must be positive")
			}
			opts.Before = now().UTC().Add(-d)
		}
		if *maxRows < 0 || *maxRows > config.MaxCheckRowsPerComponent {
			return usagef("--max-rows must be between 1 and %d", config.MaxCheckRowsPerComponent)
		}
		opts.MaxPerComponent = *maxRows
	}
	opts.DryRun = *dry

	a, err := open()
	if err != nil {
		return err
	}
	defer a.Close()
	if a.History == nil {
		return errors.New("this storage backend has no check history to prune")
	}
	res, err := a.History.PruneChecks(ctx, opts)
	if err != nil {
		return fmt.Errorf("prune checks: %w", err)
	}
	if *dry {
		fmt.Fprintf(out, "Dry run: %d check rows would be deleted (each component's latest check is kept). Nothing was deleted.\n", res.Rows)
		return nil
	}
	fmt.Fprintf(out, "Deleted %d check rows in %d batch(es) (each component's latest check is kept).\n", res.Rows, res.Batches)
	return nil
}
