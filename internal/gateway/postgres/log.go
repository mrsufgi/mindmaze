package postgres

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mrsufgi/mindmaze/internal/domain/memory"
)

// Skipped is a change that Postgres can never store, and its error code.
type Skipped struct {
	Seq  int64
	Code string
}

// Apply saves a page of a member's changes and returns the ones it had to leave out. It leaves out what Postgres
// refuses because a client sends a refused page again for ever, which would stop its sync.
func (s *Store) Apply(ctx context.Context, page memory.Page) (skipped []Skipped, err error) {
	ctx, cancel := outlasting(ctx)
	defer cancel()
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		skipped, err = applyPage(ctx, tx, page)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("applying a page: %w", err)
	}
	return skipped, nil
}

func applyPage(ctx context.Context, tx pgx.Tx, page memory.Page) ([]Skipped, error) {
	if err := lockMember(ctx, tx, page.MemberID); err != nil {
		return nil, err
	}
	done, err := savedThrough(ctx, tx, page)
	if err != nil {
		return nil, err
	}
	if page.After > done {
		return nil, memory.ErrGap
	}
	var skipped []Skipped
	for i := range page.Changes {
		change := &page.Changes[i]
		if change.Seq <= done {
			continue
		}
		err = pgx.BeginFunc(ctx, tx, func(savepoint pgx.Tx) error {
			return applyChange(ctx, savepoint, page.MemberID, change)
		})
		if refusal, ok := refusedData(err); ok {
			skipped = append(skipped, Skipped{Seq: change.Seq, Code: refusal.Code})
		} else if err != nil {
			return nil, fmt.Errorf("change %d: %w", change.Seq, err)
		}
	}
	if page.Through <= done {
		return skipped, nil
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO checkpoint (user_id, epoch, through_seq) VALUES ($1, $2, $3)
		ON CONFLICT (user_id) DO UPDATE SET epoch = EXCLUDED.epoch, through_seq = EXCLUDED.through_seq`,
		page.MemberID, page.Epoch, page.Through)
	return skipped, err
}

// savedThrough returns the last change saved in this page's epoch. A new epoch starts from nothing.
func savedThrough(ctx context.Context, tx pgx.Tx, page memory.Page) (int64, error) {
	var epoch string
	var through int64
	err := tx.QueryRow(ctx, `SELECT epoch, through_seq::bigint FROM checkpoint WHERE user_id = $1`, page.MemberID).
		Scan(&epoch, &through)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, nil
	case err != nil:
		return 0, err
	case epoch != page.Epoch:
		return 0, deleteNotes(ctx, tx, page.MemberID, true)
	}
	return through, nil
}

// refusedData finds the error of a note Postgres refuses: bad data, a broken constraint or a size limit.
func refusedData(err error) (*pgconn.PgError, bool) {
	refusal, ok := errors.AsType[*pgconn.PgError](err)
	return refusal, ok && len(refusal.Code) == 5 && slices.Contains([]string{"22", "23", "54"}, refusal.Code[:2])
}

func applyChange(ctx context.Context, tx pgx.Tx, memberID string, change *memory.Change) error {
	var err error
	switch {
	case change.SaveNote != nil:
		err = saveNote(ctx, tx, memberID, change.SaveNote)
	case change.DeleteNote != "":
		_, err = tx.Exec(ctx, `DELETE FROM observation WHERE user_id = $1 AND doc_id = $2`, memberID, change.DeleteNote)
	case change.SaveEntry != nil:
		err = saveEntry(ctx, tx, memberID, change.SaveEntry)
	case change.DeleteEntry != "":
		_, err = tx.Exec(ctx, `DELETE FROM work_entry WHERE user_id = $1 AND doc_id = $2`, memberID, change.DeleteEntry)
	case change.Move != nil:
		err = moveNotes(ctx, tx, memberID, change.Move)
	}
	return err
}

// A note is visible from the start when its project was already shared as it was written. Its type is in an index, which
// takes no long text, and is asked for in lower case.
func saveNote(ctx context.Context, tx pgx.Tx, memberID string, note *memory.Draft) error {
	_, err := tx.Exec(ctx, `
		WITH saved AS (INSERT INTO observation (user_id, doc_id, memory_session_id, project, project_key, merged_into_project,
			type, title, narrative, created_at, search)
		VALUES ($1, $2, NULLIF($3, ''), $4, $5, NULLIF($6, ''), 
			-- A private marker after the cut would be lost.
			CASE WHEN private_type(lower($7)) AND NOT private_type(left(lower($7), 100)) THEN 'sensitive' ELSE left(lower($7), 100) END,
			$8, NULLIF($9, ''), least($10, now()), to_tsvector('english', $11))
		ON CONFLICT (user_id, doc_id) DO UPDATE SET
			project = EXCLUDED.project, project_key = EXCLUDED.project_key,
			merged_into_project = EXCLUDED.merged_into_project, type = EXCLUDED.type, title = EXCLUDED.title,
			narrative = EXCLUDED.narrative, search = EXCLUDED.search
		RETURNING id)
		INSERT INTO detail (note_id, subtitle, facts, files, pictures) SELECT id, NULLIF($12, ''), $13, $14, $15 FROM saved
		ON CONFLICT (note_id) DO UPDATE SET subtitle = EXCLUDED.subtitle, facts = EXCLUDED.facts, files = EXCLUDED.files,
			pictures = EXCLUDED.pictures`,
		memberID, note.DocID, note.SessionID, note.Project, memory.ProjectKey(note.Project), note.MergedInto,
		note.Type, note.Title, note.Narrative, note.WrittenAt, note.Words, note.Subtitle, note.Facts, note.Files, note.Pictures)
	return err
}

func saveEntry(ctx context.Context, tx pgx.Tx, memberID string, entry *memory.EntryDraft) error {
	fields, err := json.Marshal(entry.Fields)
	if err != nil {
		return fmt.Errorf("encoding the fields: %w", err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO work_entry (user_id, doc_id, project, project_key, list_name, fields, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, least($7, now()))
		ON CONFLICT (user_id, doc_id) DO UPDATE SET
			project = EXCLUDED.project, project_key = EXCLUDED.project_key, fields = EXCLUDED.fields`,
		memberID, entry.DocID, entry.Project, memory.ProjectKey(entry.Project), entry.List, string(fields), entry.WrittenAt)
	return err
}

func moveNotes(ctx context.Context, tx pgx.Tx, memberID string, move *memory.Move) error {
	_, err := tx.Exec(ctx, `
		UPDATE observation SET
			project = COALESCE(NULLIF($2, ''), project),
			project_key = CASE WHEN $2 = '' THEN project_key ELSE $3 END,
			merged_into_project = COALESCE(NULLIF($4, ''), merged_into_project)
		WHERE user_id = $1 AND doc_id NOT LIKE 'sent:%' AND ($5 = '' OR project = $5) AND ($6 = '' OR memory_session_id = $6)
			AND (NOT $7 OR merged_into_project IS NULL)`,
		memberID, move.To.Project, memory.ProjectKey(move.To.Project), move.To.MergedInto,
		move.From.Project, move.From.SessionID, move.From.NotMergedIn)
	return err
}

// SaveSent stores a note independently of the sync log.
func (s *Store) SaveSent(ctx context.Context, memberID string, note memory.Draft) ([]string, error) {
	note.DocID = "sent:" + note.DocID
	var teams []string
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockMember(ctx, tx, memberID); err != nil {
			return err
		}
		if err := saveNote(ctx, tx, memberID, &note); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT t.name FROM team t JOIN membership m ON t.id = m.team_id
			WHERE m.user_id = $1 AND EXISTS (
				SELECT FROM feed(ARRAY[t.id]) WHERE user_id = $1 AND doc_id = $2)
			ORDER BY t.name`, memberID, note.DocID)
		if err != nil {
			return err
		}
		teams, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("saving sent note: %w", err)
	}
	return teams, nil
}

// ForgetSent deletes a member's sent note.
func (s *Store) ForgetSent(ctx context.Context, memberID, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM observation WHERE user_id = $1 AND doc_id = $2`, memberID, "sent:"+id)
	if err != nil {
		return fmt.Errorf("forgetting sent note: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("forgetting sent note: %w", memory.ErrNotFound)
	}
	return nil
}
