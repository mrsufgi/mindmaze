package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrsufgi/mindmaze/internal/domain/memory"
)

// SetShares makes keys the only projects a member shares with a team.
func (s *Store) SetShares(ctx context.Context, memberID, teamID string, keys []string) error {
	ctx, cancel := outlasting(ctx)
	defer cancel()
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockMember(ctx, tx, memberID); err != nil {
			return err
		}
		// The member's access can end while this waits.
		var belongs bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM membership WHERE user_id = $1 AND team_id = $2)`, memberID, teamID).Scan(&belongs); err != nil {
			return err
		}
		if !belongs {
			return memory.ErrNotMember
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO share (team_id, user_id, project_key, since)
			SELECT $2, $1, key, coalesce(
				(SELECT min(since) FROM share WHERE user_id = $1 AND team_id = $2 AND project_key IN (key, '*')),
				statement_timestamp())
			FROM (SELECT DISTINCT unnest($3::text[]) AS key) keys
			ON CONFLICT (team_id, user_id, project_key) DO UPDATE SET since = least(share.since, EXCLUDED.since)`, memberID, teamID, keys); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM share WHERE user_id = $1 AND team_id = $2
			AND NOT ('*' = ANY (coalesce($3::text[], '{}'))) AND project_key <> ALL (coalesce($3::text[], '{}'))`, memberID, teamID, keys)
		return err
	})
	if err != nil {
		return fmt.Errorf("sharing: %w", err)
	}
	return nil
}

// Backfill is what sharing older notes did.
type Backfill struct {
	RunID  int64
	Copied int64
	Since  time.Time
	Until  time.Time
}

// ShareOlder shares older notes of the projects shared with this team.
func (s *Store) ShareOlder(ctx context.Context, memberID, teamID string, days int) (Backfill, error) {
	run := Backfill{Until: time.Now()}
	run.Since = run.Until.Add(-time.Duration(days) * 24 * time.Hour)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockMember(ctx, tx, memberID); err != nil {
			return err
		}
		var before, after int64
		if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM feed(ARRAY[$2::uuid]) WHERE user_id = $1),
			nextval('backfill_run_id')`, memberID, teamID).Scan(&before, &run.RunID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE share SET since = least(since, $3) WHERE user_id = $1 AND team_id = $2`, memberID, teamID, run.Since)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return memory.ErrNotSharing
		}
		if countErr := tx.QueryRow(ctx, `SELECT count(*) FROM feed(ARRAY[$2::uuid]) WHERE user_id = $1`, memberID, teamID).Scan(&after); countErr != nil {
			return countErr
		}
		run.Copied = after - before
		return nil
	})
	if err != nil {
		return Backfill{}, fmt.Errorf("sharing older notes: %w", err)
	}
	return run, nil
}

// OpenOlder shares every older note of the projects a member shares.
func (s *Store) OpenOlder(ctx context.Context, memberID, teamName string) (notes, entries int64, _ error) {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockMember(ctx, tx, memberID); err != nil {
			return err
		}
		var teamID string
		if err := tx.QueryRow(ctx, `SELECT id::text FROM team WHERE $1 = '' OR name = $1 ORDER BY created_at, id LIMIT 1`, teamName).Scan(&teamID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("team %s: %w", teamName, memory.ErrNotFound)
			}
			return err
		}
		var oldNotes, oldEntries int64
		if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM feed(ARRAY[$2::uuid]) WHERE user_id = $1),
			(SELECT count(*) FROM work_feed(ARRAY[$2::uuid]) WHERE user_id = $1)`, memberID, teamID).Scan(&oldNotes, &oldEntries); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE share SET since = '-infinity' WHERE user_id = $1 AND team_id = $2`, memberID, teamID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return memory.ErrNotSharing
		}
		return tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM feed(ARRAY[$2::uuid]) WHERE user_id = $1) - $3,
			(SELECT count(*) FROM work_feed(ARRAY[$2::uuid]) WHERE user_id = $1) - $4`, memberID, teamID, oldNotes, oldEntries).Scan(&notes, &entries)
	})
	if err != nil {
		return 0, 0, fmt.Errorf("opening %s: %w", memberID, err)
	}
	return notes, entries, nil
}
