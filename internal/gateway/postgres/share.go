package postgres

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrsufgi/mindmaze/internal/domain/memory"
)

const (
	// projectShared holds when the author of row n shares its project.
	projectShared = `EXISTS (SELECT FROM share s WHERE s.user_id = n.user_id AND s.project_key IN (n.project_key, '*'))`
	// hideUnshared takes back what is no longer shared, so that sharing the project again later does not show it.
	hideUnshared   = ` n SET shared_at = NULL WHERE n.user_id = $1 AND n.shared_at IS NOT NULL AND NOT ` + projectShared
	hideNotes      = `UPDATE observation` + hideUnshared
	hideEntries    = `UPDATE work_entry` + hideUnshared
	openUnshared   = ` n SET shared_at = now() WHERE n.user_id = $1 AND n.shared_at IS NULL AND ` + projectShared
	openNotes      = `UPDATE observation` + openUnshared
	openEntries    = `UPDATE work_entry` + openUnshared
	backfillAtMost = 5000
)

// Shares lists the project keys a member shares.
func (s *Store) Shares(ctx context.Context, memberID string) ([]string, error) {
	rows, _ := s.pool.Query(ctx, `SELECT project_key FROM share WHERE user_id = $1 ORDER BY 1`, memberID)
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("reading the shares: %w", err)
	}
	return keys, nil
}

// SetShares makes keys the only projects a member shares.
func (s *Store) SetShares(ctx context.Context, memberID string, keys []string) error {
	ctx, cancel := outlasting(ctx)
	defer cancel()
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockMember(ctx, tx, memberID); err != nil {
			return err
		}
		// The member's access can end while this waits.
		var active bool
		if err := tx.QueryRow(ctx, `SELECT active FROM member WHERE user_id = $1`, memberID).Scan(&active); err != nil {
			return err
		}
		if !active {
			return memory.ErrNotFound
		}
		return setShares(ctx, tx, memberID, keys)
	})
	if err != nil {
		return fmt.Errorf("sharing: %w", err)
	}
	return nil
}

// setShares hides notes outside the new scope at once. Notes written before their project was first shared stay
// private, so a project keeps its `since` when the scope changes around it. The caller holds the member's lock.
func setShares(ctx context.Context, tx pgx.Tx, memberID string, keys []string) error {
	hide := func() error {
		if _, err := tx.Exec(ctx, hideNotes, memberID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, hideEntries, memberID)
		return err
	}
	if err := hide(); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO share (user_id, project_key, since)
		SELECT $1, key, COALESCE((SELECT min(since) FROM share WHERE user_id = $1 AND project_key IN (key, '*')), now())
		FROM unnest($2::text[]) key
		ON CONFLICT DO NOTHING`, memberID, keys); err != nil {
		return err
	}
	if !slices.Contains(keys, memory.AllProjects) {
		// A nil list arrives as NULL, which would delete nothing.
		if _, err := tx.Exec(ctx, `DELETE FROM share WHERE user_id = $1 AND project_key <> ALL (COALESCE($2::text[], '{}'))`,
			memberID, keys); err != nil {
			return err
		}
	}
	return hide()
}

// Backfill is what sharing older notes did.
type Backfill struct {
	RunID     int64
	Copied    int64
	Truncated bool
	Since     time.Time
	Until     time.Time
}

// ShareOlder shares a member's notes of the last days that are in shared projects, newest first.
func (s *Store) ShareOlder(ctx context.Context, memberID string, days int) (Backfill, error) {
	run := Backfill{Until: time.Now()}
	run.Since = run.Until.Add(-time.Duration(days) * 24 * time.Hour)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockMember(ctx, tx, memberID); err != nil {
			return err
		}
		var sharing bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM share WHERE user_id = $1), nextval('backfill_run_id')`, memberID).
			Scan(&sharing, &run.RunID); err != nil {
			return err
		}
		if !sharing {
			return memory.ErrNotSharing
		}
		tag, err := tx.Exec(ctx, `
			UPDATE observation SET shared_at = now() WHERE id IN (
				SELECT n.id FROM observation n
				WHERE n.user_id = $1 AND n.shared_at IS NULL AND n.created_at BETWEEN $2 AND $3 AND `+projectShared+`
				ORDER BY n.created_at DESC LIMIT $4)`, memberID, run.Since, run.Until, backfillAtMost)
		run.Copied = tag.RowsAffected()
		run.Truncated = run.Copied == backfillAtMost
		return err
	})
	if err != nil {
		return Backfill{}, fmt.Errorf("sharing older notes: %w", err)
	}
	return run, nil
}

// OpenOlder shares every older note of the projects a member shares. Notes still uploading follow by themselves.
func (s *Store) OpenOlder(ctx context.Context, memberID string) (notes, entries int64, _ error) {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockMember(ctx, tx, memberID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE share SET since = '-infinity' WHERE user_id = $1`, memberID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return memory.ErrNotSharing
		}
		if tag, err = tx.Exec(ctx, openNotes, memberID); err != nil {
			return err
		}
		notes = tag.RowsAffected()
		tag, err = tx.Exec(ctx, openEntries, memberID)
		entries = tag.RowsAffected()
		return err
	})
	if err != nil {
		return 0, 0, fmt.Errorf("opening %s: %w", memberID, err)
	}
	// Search takes half a minute on the old statistics after a large change.
	if _, err = s.pool.Exec(ctx, `VACUUM ANALYZE observation, work_entry`); err != nil {
		return 0, 0, fmt.Errorf("updating the statistics: %w", err)
	}
	return notes, entries, nil
}
