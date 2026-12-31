package postgres

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/store"
)

var _ store.CheckHistory = (*Store)(nil)

// ListChecks returns a component's checks newest first.
func (s *Store) ListChecks(ctx context.Context, component string, since time.Time, limit int) ([]core.Check, error) {
	q := `SELECT ` + checkColumns + ` FROM checks WHERE component = $1`
	args := []any{component}
	if !since.IsZero() {
		args = append(args, since.UTC())
		q += fmt.Sprintf(` AND checked_at >= $%d`, len(args))
	}
	args = append(args, limit)
	q += fmt.Sprintf(` ORDER BY checked_at DESC, id DESC LIMIT $%d`, len(args))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list checks: %w", err)
	}
	defer rows.Close()
	var out []core.Check
	for rows.Next() {
		c, err := scanCheck(rows)
		if err != nil {
			return nil, fmt.Errorf("scan check: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// newerThan is true for rows of the same component that sort after the outer
// row c (newer checked_at, or the same checked_at and a larger id).
const newerThan = `n.component = c.component AND (n.checked_at > c.checked_at OR (n.checked_at = c.checked_at AND n.id > c.id))`

// pruneWhere builds the selection shared by the dry-run count and the
// batched delete, with placeholders numbered from 1. The latest row of each
// component (nothing newer) is never selected.
func pruneWhere(opts store.PruneOptions) (string, []any) {
	var rules []string
	var args []any
	if !opts.Before.IsZero() {
		args = append(args, opts.Before.UTC())
		rules = append(rules, fmt.Sprintf(`c.checked_at < $%d`, len(args)))
	}
	if opts.MaxPerComponent > 0 {
		args = append(args, opts.MaxPerComponent)
		rules = append(rules, fmt.Sprintf(`(SELECT COUNT(*) FROM checks n WHERE `+newerThan+`) >= $%d`, len(args)))
	}
	if len(rules) == 0 {
		return "", nil
	}
	return `(` + strings.Join(rules, ` OR `) + `) AND EXISTS (SELECT 1 FROM checks n WHERE ` + newerThan + `)`, args
}

// PruneChecks removes check rows per opts; see store.PruneOptions.
func (s *Store) PruneChecks(ctx context.Context, opts store.PruneOptions) (store.PruneResult, error) {
	where, args := pruneWhere(opts)
	if where == "" {
		return store.PruneResult{}, nil
	}
	if opts.DryRun {
		var n int64
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checks c WHERE `+where, args...).Scan(&n); err != nil {
			return store.PruneResult{}, fmt.Errorf("count prunable checks: %w", err)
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
	q := fmt.Sprintf(`DELETE FROM checks WHERE id IN (SELECT c.id FROM checks c WHERE %s ORDER BY c.id LIMIT $%d)`, where, len(args)+1)
	var res store.PruneResult
	for {
		r, err := s.db.ExecContext(ctx, q, append(append([]any{}, args...), batch)...)
		if err != nil {
			return res, fmt.Errorf("prune checks: %w", err)
		}
		n, err := r.RowsAffected()
		if err != nil {
			return res, fmt.Errorf("prune checks: %w", err)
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
