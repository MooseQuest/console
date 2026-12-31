package postgres

import (
	"context"
	"time"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/store"
)

var _ store.SessionRetention = (*Store)(nil)

// RollupSessionDay implements store.SessionRetention: one transaction that
// replaces the day's rows. Errors go through sessionErr, which keeps a server
// error to its SQLSTATE.
func (s *Store) RollupSessionDay(ctx context.Context, day string, from, to time.Time, finalize bool) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, sessionErr("rollup session day", err)
	}
	defer tx.Rollback()
	var frozen int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_session_daily WHERE day = $1 AND finalized`, day).Scan(&frozen); err != nil {
		return 0, sessionErr("rollup session day", err)
	}
	if frozen > 0 {
		return 0, nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM agent_session_daily WHERE day = $1`, day); err != nil {
		return 0, sessionErr("rollup session day", err)
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO agent_session_daily
		(machine, day, cost_source, sessions, cost_usd_est, tokens_in, tokens_out, tokens_cache_read, tokens_cache_creation, finalized, computed_at)
		SELECT machine, $1::text, COALESCE(cost_source, ''), COUNT(*), SUM(cost_usd_est), SUM(tokens_in), SUM(tokens_out),
			SUM(tokens_cache_read), SUM(tokens_cache_creation), $2::boolean, $3::timestamptz
		FROM agent_sessions WHERE last_event_at >= $4 AND last_event_at < $5
		GROUP BY machine, COALESCE(cost_source, '')`,
		day, finalize, time.Now().UTC(), from.UTC(), to.UTC())
	if err != nil {
		return 0, sessionErr("rollup session day", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, sessionErr("rollup session day", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, sessionErr("rollup session day", err)
	}
	return int(n), nil
}

// NextSessionTime implements store.SessionRetention.
func (s *Store) NextSessionTime(ctx context.Context, from time.Time) (time.Time, bool, error) {
	var v *time.Time
	if err := s.db.QueryRowContext(ctx, `SELECT MIN(last_event_at) FROM agent_sessions WHERE last_event_at >= $1`, from.UTC()).Scan(&v); err != nil {
		return time.Time{}, false, sessionErr("next session time", err)
	}
	if v == nil {
		return time.Time{}, false, nil
	}
	return v.UTC(), true, nil
}

// PruneSessions implements store.SessionRetention; both last_event_at and
// updated_at must be before opts.Before.
func (s *Store) PruneSessions(ctx context.Context, opts store.PruneOptions) (store.PruneResult, error) {
	if opts.Before.IsZero() {
		return store.PruneResult{}, nil
	}
	before := opts.Before.UTC()
	const where = `last_event_at < $1 AND updated_at < $1`
	if opts.DryRun {
		var n int64
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_sessions WHERE `+where, before).Scan(&n); err != nil {
			return store.PruneResult{}, sessionErr("count prunable sessions", err)
		}
		return store.PruneResult{Rows: n}, nil
	}
	batch := opts.BatchSize
	if batch <= 0 {
		batch = store.DefaultPruneBatch
	}
	pause := opts.Pause
	if pause == 0 {
		pause = store.DefaultPrunePause
	}
	// The outer WHERE repeats the timestamp test. Under READ COMMITTED the IN
	// subquery is a snapshot, but a row updated (and committed) after it is
	// re-checked against the outer predicate on its new version, so a session
	// touched after the cutoff is never deleted.
	q := `DELETE FROM agent_sessions WHERE ` + where + ` AND (machine, session_id) IN
		(SELECT machine, session_id FROM agent_sessions WHERE ` + where + ` ORDER BY last_event_at, machine, session_id LIMIT $2)`
	var res store.PruneResult
	for {
		r, err := s.db.ExecContext(ctx, q, before, batch)
		if err != nil {
			return res, sessionErr("prune sessions", err)
		}
		n, err := r.RowsAffected()
		if err != nil {
			return res, sessionErr("prune sessions", err)
		}
		res.Rows += n
		res.Batches++
		if n < int64(batch) {
			return res, nil
		}
		if pause > 0 {
			select {
			case <-ctx.Done():
				return res, ctx.Err()
			case <-time.After(pause):
			}
		} else if err := ctx.Err(); err != nil {
			return res, err
		}
	}
}

// PruneSessionRollups implements store.SessionRetention.
func (s *Store) PruneSessionRollups(ctx context.Context, beforeDay string, dryRun bool) (int64, error) {
	if dryRun {
		var n int64
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_session_daily WHERE day < $1`, beforeDay).Scan(&n); err != nil {
			return 0, sessionErr("count prunable session rollups", err)
		}
		return n, nil
	}
	r, err := s.db.ExecContext(ctx, `DELETE FROM agent_session_daily WHERE day < $1`, beforeDay)
	if err != nil {
		return 0, sessionErr("prune session rollups", err)
	}
	n, err := r.RowsAffected()
	if err != nil {
		return 0, sessionErr("prune session rollups", err)
	}
	return n, nil
}

// ListSessionRollups implements store.SessionRetention.
func (s *Store) ListSessionRollups(ctx context.Context, fromDay, toDay string) ([]core.SessionDay, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT machine, day, cost_source, sessions, cost_usd_est, tokens_in, tokens_out,
		tokens_cache_read, tokens_cache_creation, finalized, computed_at
		FROM agent_session_daily WHERE day >= $1 AND day <= $2 ORDER BY day, machine, cost_source`, fromDay, toDay)
	if err != nil {
		return nil, sessionErr("list session rollups", err)
	}
	defer rows.Close()
	out := []core.SessionDay{}
	for rows.Next() {
		var d core.SessionDay
		if err := rows.Scan(&d.Machine, &d.Day, &d.CostSource, &d.Sessions, &d.CostUSDEst, &d.TokensIn, &d.TokensOut,
			&d.TokensCacheRead, &d.TokensCacheCreation, &d.Finalized, &d.ComputedAt); err != nil {
			return nil, sessionErr("scan session rollup", err)
		}
		d.ComputedAt = d.ComputedAt.UTC()
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, sessionErr("list session rollups", err)
	}
	return out, nil
}
