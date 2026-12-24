package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/mrsufgi/mindmaze/internal/domain/memory"
)

func hashed(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Authenticate returns the member a token belongs to. The member may have left the team.
func (s *Store) Authenticate(ctx context.Context, memberID, token string) (memory.Member, error) {
	member := memory.Member{ID: memberID}
	err := s.pool.QueryRow(ctx, `
		SELECT display_name, role, active FROM member WHERE token_sha256 = $1 AND user_id = $2`,
		hashed(token), memberID).Scan(&member.Name, &member.Role, &member.Active)
	if errors.Is(err, pgx.ErrNoRows) {
		return memory.Member{}, memory.ErrUnauthorized
	}
	if err != nil {
		return memory.Member{}, fmt.Errorf("reading the member: %w", err)
	}
	return member, nil
}

// Seats counts the active members.
func (s *Store) Seats(ctx context.Context) (int, error) {
	var seats int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM member WHERE active`).Scan(&seats); err != nil {
		return 0, fmt.Errorf("counting the members: %w", err)
	}
	return seats, nil
}

// Invite stores an invite that works once. It replaces the member's earlier unused one.
func (s *Store) Invite(ctx context.Context, member memory.Member, token string) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The invites come first, as they do in Join: the other way round the two can wait for each other.
		if err := dropInvites(ctx, tx, member.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO member (user_id, display_name, role, active) VALUES ($1, $2, $3, false)
			ON CONFLICT (user_id) DO UPDATE SET display_name = EXCLUDED.display_name, role = EXCLUDED.role`,
			member.ID, member.Name, member.Role); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO invite (token_sha256, user_id, expires_at) VALUES ($1, $2, now() + interval '3 days')`,
			hashed(token), member.ID)
		return err
	})
	if err != nil {
		return fmt.Errorf("inviting: %w", err)
	}
	return nil
}

func dropInvites(ctx context.Context, tx pgx.Tx, memberID string) error {
	_, err := tx.Exec(ctx, `DELETE FROM invite WHERE user_id = $1 AND used_at IS NULL`, memberID)
	return err
}

// CheckInvite reports ErrInvite unless the invite can still be used.
func (s *Store) CheckInvite(ctx context.Context, invite string) error {
	var usable bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT FROM invite WHERE token_sha256 = $1 AND used_at IS NULL AND expires_at > now())`,
		hashed(invite)).Scan(&usable); err != nil {
		return fmt.Errorf("reading the invite: %w", err)
	}
	if !usable {
		return memory.ErrInvite
	}
	return nil
}

// Join uses up an invite and gives its member the token to sign in with.
func (s *Store) Join(ctx context.Context, invite, token string) (memberID string, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err = tx.QueryRow(ctx, `
			UPDATE invite SET used_at = now()
			WHERE token_sha256 = $1 AND used_at IS NULL AND expires_at > now() RETURNING user_id`,
			hashed(invite)).Scan(&memberID)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE member SET token_sha256 = $1, active = true WHERE user_id = $2`,
			hashed(token), memberID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", memory.ErrInvite
	}
	if err != nil {
		return "", fmt.Errorf("joining: %w", err)
	}
	return memberID, nil
}

// Leave deletes everything the member shared and ends the membership.
func (s *Store) Leave(ctx context.Context, memberID string) error {
	ctx, cancel := outlasting(ctx)
	defer cancel()
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockMember(ctx, tx, memberID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM share WHERE user_id = $1`, memberID); err != nil {
			return err
		}
		if err := deleteNotes(ctx, tx, memberID); err != nil {
			return err
		}
		if err := dropInvites(ctx, tx, memberID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE member SET active = false WHERE user_id = $1`, memberID)
		return err
	})
	if err != nil {
		return fmt.Errorf("leaving: %w", err)
	}
	return nil
}

// Revoke takes a member's access away and hides their notes.
func (s *Store) Revoke(ctx context.Context, memberID string) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The lock comes first, as it does in Apply, and then the invites, as in Join: the other way round two of them
		// can wait for each other.
		if err := lockMember(ctx, tx, memberID); err != nil {
			return err
		}
		if err := dropInvites(ctx, tx, memberID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE member SET active = false, token_sha256 = NULL WHERE user_id = $1`, memberID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return memory.ErrNotFound
		}
		return setShares(ctx, tx, memberID, []string{})
	})
	if err != nil {
		return fmt.Errorf("revoking %s: %w", memberID, err)
	}
	return nil
}
