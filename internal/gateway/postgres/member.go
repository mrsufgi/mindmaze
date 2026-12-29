package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/mrsufgi/mindmaze/internal/domain/memory"
)

func hashed(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Authenticate returns the member a token belongs to. When supplied, memberID must match.
func (s *Store) Authenticate(ctx context.Context, memberID, token string) (memory.Member, error) {
	return s.member(ctx, `token_sha256 = $1 AND ($2 = '' OR user_id = $2)`, hashed(token), memberID)
}

// MemberByLogin returns the member who signs in to the proxy under this name.
func (s *Store) MemberByLogin(ctx context.Context, login string) (memory.Member, error) {
	return s.member(ctx, `login = lower($1)`, login)
}

func (s *Store) member(ctx context.Context, condition string, args ...any) (memory.Member, error) {
	var member memory.Member
	err := s.pool.QueryRow(ctx, `
		SELECT user_id, display_name, role, COALESCE((SELECT jsonb_agg(jsonb_build_object('id', t.id, 'name', t.name) ORDER BY t.created_at, t.id)
		FROM membership ms JOIN team t ON t.id = ms.team_id WHERE ms.user_id = member.user_id), '[]')
		FROM member WHERE `+condition, args...).Scan(&member.ID, &member.Name, &member.Role, &member.Teams)
	if errors.Is(err, pgx.ErrNoRows) {
		return memory.Member{}, memory.ErrUnauthorized
	}
	if err != nil {
		return memory.Member{}, fmt.Errorf("reading the member: %w", err)
	}
	return member, nil
}

// SetLogin records the name a member signs in to the proxy with. An empty one takes it away.
func (s *Store) SetLogin(ctx context.Context, memberID, login string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE member SET login = NULLIF(lower($2), '') WHERE user_id = $1`, memberID, login)
	if err != nil {
		return fmt.Errorf("saving the login of %s: %w", memberID, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("saving the login of %s: %w", memberID, memory.ErrNotFound)
	}
	return nil
}

// TeamStatus holds a member's sharing choices and the team's seats.
type TeamStatus struct {
	memory.Team
	Projects []string
	Seats    int
}

// Status lists sharing choices and seats for the member's teams.
func (s *Store) Status(ctx context.Context, memberID string) ([]TeamStatus, error) {
	rows, _ := s.pool.Query(ctx, `
		SELECT t.id::text, t.name, ARRAY(SELECT project_key FROM share WHERE team_id = t.id AND user_id = $1 ORDER BY 1),
			(SELECT count(*) FROM membership WHERE team_id = t.id)
		FROM team t JOIN membership ms ON ms.team_id = t.id
		WHERE ms.user_id = $1 ORDER BY t.created_at, t.id`, memberID)
	status, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (TeamStatus, error) {
		var t TeamStatus
		err := row.Scan(&t.ID, &t.Name, &t.Projects, &t.Seats)
		return t, err
	})
	if err != nil {
		return nil, fmt.Errorf("reading team status: %w", err)
	}
	return status, nil
}

// Invite stores an invite that works once. It replaces the member's earlier unused one.
func (s *Store) Invite(ctx context.Context, member memory.Member, token string) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockMember(ctx, tx, member.ID); err != nil {
			return err
		}
		// The invites come first, as they do in Join: the other way round the two can wait for each other.
		if err := dropInvites(ctx, tx, member.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO member (user_id, display_name, role) VALUES ($1, $2, $3)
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
		if lookupErr := tx.QueryRow(ctx, `SELECT user_id FROM invite WHERE token_sha256 = $1 AND used_at IS NULL AND expires_at > now()`, hashed(invite)).Scan(&memberID); lookupErr != nil {
			return lookupErr
		}
		if lockErr := lockMember(ctx, tx, memberID); lockErr != nil {
			return lockErr
		}
		err = tx.QueryRow(ctx, `
			UPDATE invite SET used_at = now()
			WHERE token_sha256 = $1 AND used_at IS NULL AND expires_at > now() RETURNING user_id`,
			hashed(invite)).Scan(&memberID)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE member SET token_sha256 = $1 WHERE user_id = $2`,
			hashed(token), memberID)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO membership (team_id, user_id)
			SELECT id, $1 FROM team ORDER BY created_at, id LIMIT 1 ON CONFLICT DO NOTHING`, memberID)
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

// Leave takes the member out of a team and deletes their notes when it was their last.
func (s *Store) Leave(ctx context.Context, memberID, teamID string) error {
	ctx, cancel := outlasting(ctx)
	defer cancel()
	return s.leave(ctx, memberID, teamID, false)
}

// Remove takes a member out of a team while keeping their notes.
func (s *Store) Remove(ctx context.Context, name, id string) error {
	return s.leave(ctx, id, name, true)
}

func (s *Store) leave(ctx context.Context, memberID, team string, keepNotes bool) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockMember(ctx, tx, memberID); err != nil {
			return err
		}
		// Lock unused invites before deciding whether the last membership is gone.
		if _, err := tx.Exec(ctx, `SELECT FROM invite WHERE user_id = $1 AND used_at IS NULL FOR UPDATE`, memberID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM membership USING team WHERE team.id = membership.team_id AND user_id = $1
			AND CASE WHEN $3 THEN team.name = $2 ELSE team.id::text = $2 END`, memberID, team, keepNotes)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return memory.ErrNotMember
		}
		var remaining bool
		if remainingErr := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM membership WHERE user_id = $1)`, memberID).Scan(&remaining); remainingErr != nil {
			return remainingErr
		}
		if remaining {
			return nil
		}
		if keepNotes {
			return errors.New("cannot remove the last team; use revoke")
		}
		if inviteErr := dropInvites(ctx, tx, memberID); inviteErr != nil {
			return inviteErr
		}
		return deleteNotes(ctx, tx, memberID, false)
	})
	if err != nil {
		return fmt.Errorf("leaving: %w", err)
	}
	return nil
}

// Revoke takes a member's access away and hides their notes.
func (s *Store) Revoke(ctx context.Context, memberID string) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockMember(ctx, tx, memberID); err != nil {
			return err
		}
		if err := dropInvites(ctx, tx, memberID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE member SET token_sha256 = NULL WHERE user_id = $1`, memberID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return memory.ErrNotFound
		}
		_, err = tx.Exec(ctx, `DELETE FROM membership WHERE user_id = $1`, memberID)
		return err
	})
	if err != nil {
		return fmt.Errorf("revoking %s: %w", memberID, err)
	}
	return nil
}

// Add creates a team if needed and adds existing members.
func (s *Store) Add(ctx context.Context, name string, ids []string) error {
	ids = slices.Clone(ids)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		for _, id := range ids {
			if err := lockMember(ctx, tx, id); err != nil {
				return err
			}
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM member WHERE user_id = $1)`, id).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("member %s: %w", id, memory.ErrNotFound)
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO team(name) VALUES ($1) ON CONFLICT (name) DO NOTHING`, name); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO membership (team_id, user_id) SELECT id, unnest($2::text[]) FROM team WHERE name = $1 ON CONFLICT DO NOTHING`, name, ids)
		return err
	})
	if err != nil {
		return fmt.Errorf("adding to team: %w", err)
	}
	return nil
}
