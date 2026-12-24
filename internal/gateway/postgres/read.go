package postgres

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype/zeronull"

	"github.com/mrsufgi/mindmaze/internal/domain/memory"
)

// noteColumns is what search.sql returns too.
const noteColumns = `id::text, user_id, display_name, project, type, title, narrative, created_at`

func toNote(row pgx.CollectableRow) (memory.Note, error) {
	var note memory.Note
	err := row.Scan(&note.ID, &note.AuthorID, &note.Author, &note.Project, &note.Type, &note.Title,
		(*zeronull.Text)(&note.Narrative), &note.WrittenAt)
	return note, err
}

// Ask answers a question from the team's shared notes with at most limit of them.
func (s *Store) Ask(ctx context.Context, text string, limit int) (memory.Answer, error) {
	members, err := s.members(ctx)
	if err != nil {
		return memory.Answer{}, err
	}
	question := memory.ParseQuestion(text, members)
	var hasWords bool
	if err = s.pool.QueryRow(ctx, `SELECT numnode(plainto_tsquery('english', $1)) > 0`, question.Topic).
		Scan(&hasWords); err != nil {
		return memory.Answer{}, fmt.Errorf("reading the question: %w", err)
	}
	if !hasWords {
		newest, listErr := s.newest(ctx, question.NamedIDs(), limit)
		return memory.Answer{Notes: newest}, listErr
	}
	// A slash can join the parts of a path or two words, so both readings are searched.
	words := question.Topic + " " + strings.ReplaceAll(question.Topic, "/", " ")
	// The question waits for its turn before the model reads it, as a long one takes much memory.
	conn, err := s.searches.Acquire(ctx)
	if err != nil {
		return memory.Answer{}, fmt.Errorf("searching: %w", err)
	}
	defer conn.Release()
	var vector []float32
	if s.model != nil {
		if vector, err = s.model.Question(question.Topic); err != nil {
			return memory.Answer{}, modelError{fmt.Errorf("reading a question: %w", err)}
		}
	}
	rows, _ := conn.Query(ctx, searchSQL, words, question.NamedIDs(), limit, vector)
	notes, err := pgx.CollectRows(rows, toNote)
	if err != nil {
		return memory.Answer{}, fmt.Errorf("searching: %w", err)
	}
	return memory.Answer{Notes: notes, Silent: question.Silent(notes, limit)}, nil
}

func (s *Store) members(ctx context.Context) ([]memory.Member, error) {
	rows, _ := s.pool.Query(ctx, `
		SELECT user_id, display_name, role, active, EXISTS (SELECT FROM share s WHERE s.user_id = m.user_id)
		FROM member m WHERE active ORDER BY display_name`)
	members, err := pgx.CollectRows(rows, pgx.RowToStructByPos[memory.Member])
	if err != nil {
		return nil, fmt.Errorf("reading the members: %w", err)
	}
	return members, nil
}

// newest lists the latest notes of each member, about limit in all.
func (s *Store) newest(ctx context.Context, memberIDs []string, limit int) ([]memory.Note, error) {
	each := max(len(memberIDs), 1)
	rows, _ := s.searches.Query(ctx, `
		SELECT f.* FROM unnest($1::text[]) m (user_id) CROSS JOIN LATERAL (
			SELECT `+noteColumns+` FROM feed WHERE user_id = m.user_id ORDER BY created_at DESC, feed.id DESC LIMIT $2) f`,
		memberIDs, (limit+each-1)/each)
	notes, err := pgx.CollectRows(rows, toNote)
	if err != nil {
		return nil, fmt.Errorf("listing the newest notes: %w", err)
	}
	return notes, nil
}

// Recent lists the latest notes teammates wrote in a project.
func (s *Store) Recent(ctx context.Context, readerID, projectKey string, limit int) ([]memory.Note, error) {
	rows, _ := s.pool.Query(ctx, `
		SELECT `+noteColumns+` FROM feed WHERE project_key = $1 AND user_id <> $2 ORDER BY created_at DESC, feed.id DESC LIMIT $3`,
		projectKey, readerID, limit)
	notes, err := pgx.CollectRows(rows, toNote)
	if err != nil {
		return nil, fmt.Errorf("reading the recent notes: %w", err)
	}
	return notes, nil
}

// Note opens one shared note.
func (s *Store) Note(ctx context.Context, id int64) (memory.Note, error) {
	rows, _ := s.pool.Query(ctx, `SELECT `+noteColumns+` FROM feed WHERE id = $1`, id)
	note, err := pgx.CollectExactlyOneRow(rows, toNote)
	if errors.Is(err, pgx.ErrNoRows) {
		return memory.Note{}, memory.ErrNotFound
	}
	if err != nil {
		return memory.Note{}, fmt.Errorf("reading the note: %w", err)
	}
	return note, nil
}

// Filter narrows a list of notes. An empty field matches every note.
type Filter struct {
	AuthorID string
	Project  string
	Words    string
	// Before is the id of the last note of the page before.
	Before int64
}

// Notes lists shared notes, the latest arrival first.
func (s *Store) Notes(ctx context.Context, filter Filter, limit int) ([]memory.Note, error) {
	rows, _ := s.pool.Query(ctx, `
		SELECT `+noteColumns+` FROM feed
		WHERE ($1 = '' OR user_id = $1) AND ($2 = '' OR project_key = $6)
			AND ($3 = '' OR search @@ plainto_tsquery('english', $3)) AND ($4::bigint = 0 OR feed.id < $4)
		ORDER BY feed.id DESC LIMIT $5`,
		filter.AuthorID, filter.Project, filter.Words, filter.Before, limit, memory.ProjectKey(filter.Project))
	notes, err := pgx.CollectRows(rows, toNote)
	if err != nil {
		return nil, fmt.Errorf("listing the notes: %w", err)
	}
	return notes, nil
}

// Scopes lists every author's shared projects that have a note.
func (s *Store) Scopes(ctx context.Context) ([]memory.Scope, error) {
	rows, _ := s.pool.Query(ctx, `SELECT DISTINCT user_id, display_name, project FROM feed ORDER BY 2, 3`)
	scopes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[memory.Scope])
	if err != nil {
		return nil, fmt.Errorf("listing the projects: %w", err)
	}
	return scopes, nil
}

// Board returns every shared work list as it stands now.
func (s *Store) Board(ctx context.Context) ([]*memory.List, error) {
	rows, _ := s.pool.Query(ctx, `
		SELECT id, user_id, display_name, project, list_name, fields, created_at FROM work_feed ORDER BY created_at, id`)
	entries, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (memory.Entry, error) {
		var entry memory.Entry
		var fields []byte
		if err := row.Scan(&entry.ID, &entry.AuthorID, &entry.Author, &entry.Project, &entry.List, &fields,
			&entry.WrittenAt); err != nil {
			return entry, err
		}
		var err error
		entry.Fields, err = toFields(fields)
		return entry, err
	})
	if err != nil {
		return nil, fmt.Errorf("reading the work lists: %w", err)
	}
	return memory.Replay(entries), nil
}

// toFields reads an object member by member, as a map would lose their order.
func toFields(object []byte) (memory.Fields, error) {
	decoder := jsontext.NewDecoder(bytes.NewReader(object))
	if _, err := decoder.ReadToken(); err != nil {
		return nil, err
	}
	var fields memory.Fields
	for decoder.PeekKind() == jsontext.KindString {
		name, err := decoder.ReadToken()
		if err != nil {
			return nil, err
		}
		field := memory.Field{Name: name.String()}
		err = json.UnmarshalDecode(decoder, &field.Value)
		if err != nil {
			return nil, err
		}
		fields = append(fields, field)
	}
	return fields, nil
}
