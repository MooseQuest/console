package app

import (
	"context"
	"log/slog"

	"github.com/moosequest/console/internal/obs"
	"github.com/moosequest/console/internal/status"
)

// staleSweepSink is the sink label of sweep failures on
// console_notify_sent_total, the series the ConsoleNotifyErrors alert watches.
const staleSweepSink = "stale_sweeper"

// RunStaleSweeper notifies when a push component goes stale and when it comes
// back: a sweep at once (silent, it only records the current state), then one
// every CONSOLE_STALE_SWEEP_INTERVAL, until ctx is cancelled. It blocks, so run
// it in a goroutine, and only from `serve`. It returns at once when the
// interval is 0. Run it on exactly one replica.
func (a *App) RunStaleSweeper(ctx context.Context) {
	interval := a.Config.StaleSweepInterval
	if interval <= 0 {
		slog.Info("stale sweeper", "state", "off")
		return
	}
	slog.Info("stale sweeper", "state", "on", "interval", interval.String())
	counter := a.Obs.Counter("console_notify_sent_total", obs.L("sink", staleSweepSink), obs.L("outcome", "error"))
	status.NewSweeper(a.Status, interval, counter.Inc).Run(ctx)
}
