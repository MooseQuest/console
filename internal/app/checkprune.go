package app

import (
	"context"
	"log/slog"
	"time"

	"github.com/moosequest/console/internal/store"
)

// checkPruneInterval is how often the check pruner runs. The first pass also
// waits one full interval: a restart never prunes at boot.
const checkPruneInterval = 24 * time.Hour

// CheckPruneOptions returns the prune selection implied by the configured
// retention at time now: the age cutoff (unless retention is 0) and the
// per-component cap (unless 0). ok is false when both are off, which means
// check history is kept forever.
func (a *App) CheckPruneOptions(now time.Time) (opts store.PruneOptions, ok bool) {
	if days := a.Config.CheckRetentionDays; days > 0 {
		opts.Before = now.Add(-a.Config.CheckRetention())
	}
	opts.MaxPerComponent = a.Config.CheckMaxRowsPerComponent
	return opts, !opts.Before.IsZero() || opts.MaxPerComponent > 0
}

// RunCheckPruner deletes check history older than CONSOLE_CHECK_RETENTION_DAYS
// (and beyond CONSOLE_CHECK_MAX_ROWS_PER_COMPONENT when set), once per day
// until ctx is cancelled. The first pass runs one full interval after start,
// never at boot. It blocks, so run it in a goroutine, and only from `serve`:
// other commands never prune. It returns at once when the backend has no check
// history or retention is off (0 days and no row cap). Each component's latest
// check is never deleted. Every pass logs counts only; failures are logged and
// retried on the next tick.
func (a *App) RunCheckPruner(ctx context.Context) {
	if a.History == nil {
		slog.Info("check retention", "state", "unavailable", "reason", "store has no check history")
		return
	}
	if _, ok := a.CheckPruneOptions(time.Now()); !ok {
		slog.Info("check retention", "retention", "forever")
		return
	}
	attrs := []any{"first_prune_in", checkPruneInterval.String()}
	if d := a.Config.CheckRetentionDays; d > 0 {
		attrs = append(attrs, "retention", retentionLabel(d))
	}
	if m := a.Config.CheckMaxRowsPerComponent; m > 0 {
		attrs = append(attrs, "max_rows_per_component", m)
	}
	slog.Info("check retention", attrs...)
	a.runCheckPruneLoop(ctx, checkPruneInterval, time.Now)
}

// runCheckPruneLoop waits one interval, prunes, and repeats until ctx is done.
func (a *App) runCheckPruneLoop(ctx context.Context, interval time.Duration, now func() time.Time) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.pruneChecksOnce(ctx, now)
		}
	}
}

// pruneChecksOnce runs one batched prune and logs the counts.
func (a *App) pruneChecksOnce(ctx context.Context, now func() time.Time) {
	opts, ok := a.CheckPruneOptions(now().UTC())
	if !ok {
		return
	}
	res, err := a.History.PruneChecks(ctx, opts)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("check prune failed", "deleted", res.Rows, "batches", res.Batches, "err", err)
		}
		return
	}
	slog.Info("checks pruned", "deleted", res.Rows, "batches", res.Batches)
}
