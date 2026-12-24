package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// modelError is an error of the model. The model sees only numbers, so the message quotes no text.
type modelError struct{ error }

// FillVectors makes the vectors of the latest few notes in the queue and returns how many. It leaves out a note the
// model cannot read, which is then found by its words only.
func (s *Store) FillVectors(ctx context.Context) (int, error) {
	var made int
	var unreadable []error
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The lock makes an edit wait, or the vector of the old text could land on the new one. A note that is being
		// edited, or that another server is at, is left for later.
		rows, _ := tx.Query(ctx, `
			WITH waiting AS MATERIALIZED (
				SELECT note_id FROM embedding WHERE vector IS NULL ORDER BY note_id DESC LIMIT 16)
			SELECT id, left(title || '. ' || coalesce(narrative, ''), 900)
			FROM waiting JOIN observation o ON o.id = note_id FOR UPDATE OF o SKIP LOCKED`)
		notes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
			ID   int64
			Text string
		}])
		if err != nil {
			return err
		}
		var changes pgx.Batch
		for _, note := range notes {
			vector, modelErr := s.model.Note(note.Text)
			if modelErr != nil {
				unreadable = append(unreadable, modelError{fmt.Errorf("reading note %d: %w", note.ID, modelErr)})
				changes.Queue(`DELETE FROM embedding WHERE note_id = $1`, note.ID)
				continue
			}
			changes.Queue(`UPDATE embedding SET vector = $2::real[] WHERE note_id = $1`, note.ID, vector)
		}
		made = len(notes) - len(unreadable)
		// A model that reads none of them is broken, and the notes wait until it works again.
		if made == 0 {
			return nil
		}
		return tx.SendBatch(ctx, &changes).Close()
	})
	if err != nil {
		return 0, fmt.Errorf("making vectors: %w", err)
	}
	return made, errors.Join(unreadable...)
}
