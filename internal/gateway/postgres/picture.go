package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/mrsufgi/mindmaze/internal/domain/memory"
)

// SavePicture keeps a picture, or replaces the one its owner sent before under the same id. It reports ErrNotFound when
// the id is of a picture of someone else.
func (s *Store) SavePicture(ctx context.Context, picture *memory.Picture) error {
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO picture (id, user_id, recipe, encoder, width, height, webp) VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (id) DO UPDATE SET recipe = EXCLUDED.recipe, encoder = EXCLUDED.encoder, width = EXCLUDED.width,
			height = EXCLUDED.height, webp = EXCLUDED.webp
		WHERE picture.user_id = EXCLUDED.user_id`,
		picture.ID, picture.OwnerID, picture.Recipe, picture.Encoder, picture.Width, picture.Height, picture.WebP)
	if err != nil {
		return fmt.Errorf("saving a picture: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("saving a picture: %w", memory.ErrNotFound)
	}
	return nil
}

// Picture returns a picture to its owner, and to a reader in one of the teams when a note they can read has it. The note
// must be of the picture's owner: anyone can write the id of any picture in a note.
func (s *Store) Picture(ctx context.Context, readerID string, teams []string, id string) (memory.Picture, error) {
	picture := memory.Picture{ID: id}
	err := s.pool.QueryRow(ctx, `
		SELECT user_id, recipe, encoder, width, height, webp FROM picture p
		WHERE id = $1 AND (user_id = $2 OR EXISTS (
			SELECT FROM feed($3) f WHERE f.user_id = p.user_id
				AND f.id IN (SELECT note_id FROM detail WHERE pictures @> ARRAY[$1])))`, id, readerID, teams).
		Scan(&picture.OwnerID, &picture.Recipe, &picture.Encoder, &picture.Width, &picture.Height, &picture.WebP)
	if errors.Is(err, pgx.ErrNoRows) {
		return memory.Picture{}, memory.ErrNotFound
	}
	if err != nil {
		return memory.Picture{}, fmt.Errorf("reading a picture: %w", err)
	}
	return picture, nil
}

// DeletePicture deletes a member's own picture.
func (s *Store) DeletePicture(ctx context.Context, ownerID, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM picture WHERE user_id = $1 AND id = $2`, ownerID, id)
	if err != nil {
		return fmt.Errorf("deleting a picture: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return memory.ErrNotFound
	}
	return nil
}
