package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/store"
)

var _ store.SessionRetention = (*Store)(nil)

// RollupSessionDay implements store.SessionRetention. The day's rows are
// replaced inside one transaction, so a reader never sees a half-written day
// and running it twice yields the same rows.
func (s *Store) RollupSessionDay(ctx context.Context, day string, from, to time.Time, finalize bool) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("rollup session day: %w", err)
	}
	defer tx.Rollback()
	var frozen int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_session_daily WHERE day = ?1 AND finalized = 1`, day).Scan(&frozen); err != nil {
		return 0, fmt.Errorf("rollup session day: %w", err)
	}
	if frozen > 0 {
		return 0, nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM agent_session_daily WHERE day = ?1`, day); err != nil {
		return 0, fmt.Errorf("rollup session day: %w", err)
	}
	fin := 0
	if finalize {
		fin = 1
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO agent_session_daily
		(machine, day, cost_source, sessions, cost_usd_est, tokens_in, tokens_out, tokens_cache_read, tokens_cache_creation, finalized, computed_at)
		SELECT machine, ?1, COALESCE(cost_source, ''), COUNT(*), SUM(cost_usd_est), SUM(tokens_in), SUM(tokens_out),
			SUM(tokens_cache_read), SUM(tokens_cache_creation), ?2, ?3
		FROM agent_sessions WHERE last_event_at >= ?4 AND last_event_at < ?5
		GROUP BY machine, COALESCE(cost_source, '')`,
		day, fin, fmtKeyTime(time.Now()), fmtKeyTime(from), fmtKeyTime(to))
	if err != nil {
		return 0, fmt.Errorf("rollup session day: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("rollup session day: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("rollup session day: %w", err)
	}
	return int(n), nil
}

// NextSessionTime implements store.SessionRetention.
func (s *Store) NextSessionTime(ctx context.Context, from time.Time) (time.Time, bool, error) {
	var v sql.NullString
	if err := s.rdb.QueryRowContext(ctx, `SELECT MIN(last_event_at) FROM agent_sessions WHERE last_event_at >= ?1`, fmtKeyTime(from)).Scan(&v); err != nil {
		return time.Time{}, false, fmt.Errorf("next session time: %w", err)
	}
	if !v.Valid {
		return time.Time{}, false, nil
	}
	t, err := time.Parse(time.RFC3339Nano, v.String)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("next session time: %w", err)
	}
	return t.UTC(), true, nil
}

// PruneSessions implements store.SessionRetention. A row goes only when both
// last_event_at and updated_at are before opts.Before, so a live session that
// a collector keeps reporting survives an old last_event_at.
func (s *Store) PruneSessions(ctx context.Context, opts store.PruneOptions) (store.PruneResult, error) {
	if opts.Before.IsZero() {
		return store.PruneResult{}, nil
	}
	before := fmtKeyTime(opts.Before)
	const where = `last_event_at < ?1 AND updated_at < ?1`
	if opts.DryRun {
		var n int64
		if err := s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_sessions WHERE `+where, before).Scan(&n); err != nil {
			return store.PruneResult{}, fmt.Errorf("count prunable sessions: %w", err)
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
	// One statement under SQLite's write lock, so the subquery and the delete
	// see the same rows; the outer WHERE repeats the timestamp test anyway so
	// both stores state the same rule (see the Postgres store).
	q := `DELETE FROM agent_sessions WHERE ` + where + ` AND (machine, session_id) IN
		(SELECT machine, session_id FROM agent_sessions WHERE ` + where + ` ORDER BY last_event_at, machine, session_id LIMIT ?2)`
	var res store.PruneResult
	for {
		r, err := s.db.ExecContext(ctx, q, before, batch)
		if err != nil {
			return res, fmt.Errorf("prune sessions: %w", err)
		}
		n, err := r.RowsAffected()
		if err != nil {
			return res, fmt.Errorf("prune sessions: %w", err)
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
		if err := s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_session_daily WHERE day < ?1`, beforeDay).Scan(&n); err != nil {
			return 0, fmt.Errorf("count prunable session rollups: %w", err)
		}
		return n, nil
	}
	r, err := s.db.ExecContext(ctx, `DELETE FROM agent_session_daily WHERE day < ?1`, beforeDay)
	if err != nil {
		return 0, fmt.Errorf("prune session rollups: %w", err)
	}
	n, err := r.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("prune session rollups: %w", err)
	}
	return n, nil
}

// ListSessionRollups implements store.SessionRetention.
func (s *Store) ListSessionRollups(ctx context.Context, fromDay, toDay string) ([]core.SessionDay, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT machine, day, cost_source, sessions, cost_usd_est, tokens_in, tokens_out,
		tokens_cache_read, tokens_cache_creation, finalized, computed_at
		FROM agent_session_daily WHERE day >= ?1 AND day <= ?2 ORDER BY day, machine, cost_source`, fromDay, toDay)
	if err != nil {
		return nil, fmt.Errorf("list session rollups: %w", err)
	}
	defer rows.Close()
	out := []core.SessionDay{}
	for rows.Next() {
		var (
			d        core.SessionDay
			fin      int
			computed string
		)
		if err := rows.Scan(&d.Machine, &d.Day, &d.CostSource, &d.Sessions, &d.CostUSDEst, &d.TokensIn, &d.TokensOut,
			&d.TokensCacheRead, &d.TokensCacheCreation, &fin, &computed); err != nil {
			return nil, fmt.Errorf("scan session rollup: %w", err)
		}
		d.Finalized = fin != 0
		if d.ComputedAt, err = time.Parse(time.RFC3339Nano, computed); err != nil {
			return nil, fmt.Errorf("scan session rollup: %w", err)
		}
		d.ComputedAt = d.ComputedAt.UTC()
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list session rollups: %w", err)
	}
	return out, nil
}
