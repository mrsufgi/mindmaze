package postgres

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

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
func (s *Store) Ask(ctx context.Context, teams []string, text string, limit int) (memory.Answer, error) {
	// The server sends no answer after a minute, so a search that waits for longer would only keep others waiting.
	ctx, cancel := context.WithTimeout(ctx, 50*time.Second)
	defer cancel()
	members, err := s.members(ctx, teams)
	if err != nil {
		return memory.Answer{}, err
	}
	question := memory.ParseQuestion(text, members, time.Now())
	if question.NoteID > 0 {
		return s.whole(ctx, teams, question.NoteID)
	}
	var hasWords bool
	if err = s.pool.QueryRow(ctx, `SELECT numnode(plainto_tsquery('english', $1)) > 0`, question.SpecificTopic()).
		Scan(&hasWords); err != nil {
		return memory.Answer{}, fmt.Errorf("reading the question: %w", err)
	}
	if !hasWords {
		newest, listErr := s.newest(ctx, teams, question, limit)
		return memory.Answer{Filters: question.Filters(), Notes: newest, Silent: question.Silent(newest, limit)}, listErr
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
	rows, _ := conn.Query(ctx, searchSQL, words, question.NamedIDs(), limit, vector,
		zeronull.Timestamptz(question.Since), question.Types, question.Files, teams)
	notes, err := pgx.CollectRows(rows, toNote)
	if err != nil {
		return memory.Answer{}, fmt.Errorf("searching: %w", err)
	}
	return memory.Answer{Filters: question.Filters(), Notes: notes, Silent: question.Silent(notes, limit)}, nil
}

// members lists everyone in the teams, also who shares nothing: a question about them must not find the notes of others.
func (s *Store) members(ctx context.Context, teams []string) ([]memory.Member, error) {
	rows, _ := s.pool.Query(ctx, `
		SELECT user_id, display_name, EXISTS (SELECT FROM share s WHERE s.user_id = m.user_id AND s.team_id = ANY ($1))
		FROM member m WHERE user_id IN (SELECT user_id FROM membership WHERE team_id = ANY ($1)) ORDER BY display_name`, teams)
	members, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (memory.Member, error) {
		var m memory.Member
		err := row.Scan(&m.ID, &m.Name, &m.Shares)
		return m, err
	})
	if err != nil {
		return nil, fmt.Errorf("reading the members: %w", err)
	}
	return members, nil
}

// newest lists the latest sessions of each member a question names, or of everyone when it has filters or words and names nobody.
// People take turns, and each person's sessions take turns too.
func (s *Store) newest(ctx context.Context, teams []string, question memory.Question, limit int) ([]memory.Note, error) {
	// The index picks the latest matching ids. The lateral lookup keeps the session read to those ids.
	rows, _ := s.searches.Query(ctx, `
		WITH picked AS (
			SELECT id, turn, latest, latest_id FROM (
				SELECT id, latest, latest_id, row_number() OVER (PARTITION BY m.user_id ORDER BY nth, latest DESC, latest_id DESC) AS turn
				FROM (SELECT DISTINCT user_id FROM share WHERE team_id = ANY ($6)) m CROSS JOIN LATERAL (
					SELECT id, row_number() OVER (PARTITION BY session ORDER BY
						CASE WHEN type IN ('decision', 'correction') THEN 1
							WHEN type IN ('feature', 'bugfix', 'refactor', 'change') THEN 2
							WHEN type = 'discovery' THEN 3 ELSE 4 END, created_at DESC, id DESC) AS nth,
						first_value(created_at) OVER recent AS latest, first_value(id) OVER recent AS latest_id
					FROM (
						SELECT id FROM feed($6, $3, $4, $5) f WHERE f.user_id = m.user_id
						ORDER BY created_at DESC, id DESC LIMIT 10000) newest
					CROSS JOIN LATERAL (SELECT memory_session_id, type, created_at FROM observation WHERE id = newest.id OFFSET 0) o
					CROSS JOIN LATERAL (SELECT COALESCE(memory_session_id, id::text) AS session) s
					WINDOW recent AS (PARTITION BY session ORDER BY created_at DESC, id DESC)) f
				WHERE m.user_id = ANY ($1) OR cardinality($1) = 0 AND (num_nonnulls($3, $4, $5) > 0 OR $7)) f
			ORDER BY turn, latest DESC, latest_id DESC LIMIT $2)
		SELECT `+noteColumns+` FROM picked JOIN feed($6) AS feed USING (id)
		ORDER BY turn, latest DESC, latest_id DESC`,
		question.NamedIDs(), limit, zeronull.Timestamptz(question.Since), question.Types, question.Files, teams, question.Topic != "")
	notes, err := pgx.CollectRows(rows, toNote)
	if err != nil {
		return nil, fmt.Errorf("listing the newest notes: %w", err)
	}
	return notes, nil
}

// Recent lists one note for each of the 6 latest sessions every teammate had in a project: the latest decision or
// correction, or else the latest change, or else the latest discovery. A session with none of them is not a session here.
// It looks at each teammate's latest 10,000 notes, so a longer session can hide older ones and its own early decision.
func (s *Store) Recent(ctx context.Context, teams []string, readerID, projectKey string) ([]memory.Note, error) {
	// The index picks the ids first. A lateral lookup reads the sessions of those notes by id.
	rows, _ := s.pool.Query(ctx, `
		SELECT `+noteColumns+` FROM feed($3) AS feed WHERE id IN (
			SELECT best.id FROM (SELECT DISTINCT user_id FROM share WHERE team_id = ANY ($3)) m CROSS JOIN LATERAL (
				SELECT id FROM (
					SELECT DISTINCT ON (session) id, max(created_at) OVER (PARTITION BY session) AS latest
					FROM (
						SELECT id FROM feed($3) AS feed
						WHERE project_key = $1 AND user_id = m.user_id
							AND type IN ('decision', 'correction', 'feature', 'bugfix', 'refactor', 'change', 'discovery')
						ORDER BY created_at DESC, id DESC LIMIT 10000) newest
					CROSS JOIN LATERAL (SELECT memory_session_id, type, created_at FROM observation WHERE id = newest.id OFFSET 0) o
					CROSS JOIN LATERAL (SELECT COALESCE(memory_session_id, id::text) AS session) s
					ORDER BY session, CASE WHEN type IN ('decision', 'correction') THEN 1 WHEN type = 'discovery' THEN 3 ELSE 2 END, created_at DESC, id DESC) shown
				ORDER BY latest DESC, id DESC LIMIT 6) best
			WHERE m.user_id <> $2)
		ORDER BY created_at DESC, feed.id DESC`,
		projectKey, readerID, teams)
	notes, err := pgx.CollectRows(rows, toNote)
	if err != nil {
		return nil, fmt.Errorf("reading the recent notes: %w", err)
	}
	return notes, nil
}

// Note opens one shared note.
func (s *Store) Note(ctx context.Context, teams []string, id int64) (memory.Note, error) {
	rows, _ := s.pool.Query(ctx, `SELECT `+noteColumns+` FROM feed($2) WHERE id = $1`, id, teams)
	note, err := pgx.CollectExactlyOneRow(rows, toNote)
	if errors.Is(err, pgx.ErrNoRows) {
		return memory.Note{}, memory.ErrNotFound
	}
	if err != nil {
		return memory.Note{}, fmt.Errorf("reading the note: %w", err)
	}
	return note, nil
}

// whole opens a note with its details. A note that is not there, or that the asker may not know of, is no error here
// but an empty answer. That answer tells that the question was read as an id: people also write #12 for a pull request.
func (s *Store) whole(ctx context.Context, teams []string, id int64) (memory.Answer, error) {
	note, err := s.Note(ctx, teams, id)
	if errors.Is(err, memory.ErrNotFound) {
		return memory.Answer{Filters: "note:" + strconv.FormatInt(id, 10)}, nil
	}
	if err != nil {
		return memory.Answer{}, err
	}
	var detail memory.Detail
	err = s.pool.QueryRow(ctx, `
		SELECT subtitle, facts, files, ARRAY(SELECT p.id FROM unnest(pictures) WITH ORDINALITY AS had (id, place)
			JOIN picture p USING (id) WHERE p.user_id = f.user_id ORDER BY place)
		FROM feed($2) f JOIN detail ON note_id = f.id WHERE f.id = $1`, id, teams).
		Scan((*zeronull.Text)(&detail.Subtitle), &detail.Facts, &detail.Files, &detail.Pictures)
	// A note from before there were details has none.
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return memory.Answer{}, fmt.Errorf("reading the details of a note: %w", err)
	}
	rows, _ := s.pool.Query(ctx, `
		WITH session AS (
			SELECT f.id, row_number() OVER (ORDER BY f.created_at, f.id) AS place
			FROM feed($2) opened JOIN feed($2) f USING (user_id, memory_session_id) WHERE opened.id = $1)
		SELECT `+noteColumns+` FROM session JOIN feed($2) USING (id)
		WHERE abs(place - (SELECT place FROM session WHERE id = $1)) <= 5 ORDER BY place`, id, teams)
	if detail.Session, err = pgx.CollectRows(rows, toNote); err != nil {
		return memory.Answer{}, fmt.Errorf("reading the session of a note: %w", err)
	}
	return memory.Answer{Notes: []memory.Note{note}, Detail: &detail}, nil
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
func (s *Store) Notes(ctx context.Context, teams []string, filter Filter, limit int) ([]memory.Note, error) {
	rows, _ := s.pool.Query(ctx, `
		SELECT `+noteColumns+` FROM feed($7) AS feed
		WHERE ($1 = '' OR user_id = $1) AND ($2 = '' OR project_key = $6)
			AND ($3 = '' OR search @@ plainto_tsquery('english', $3)) AND ($4::bigint = 0 OR feed.id < $4)
		ORDER BY feed.id DESC LIMIT $5`,
		filter.AuthorID, filter.Project, filter.Words, filter.Before, limit, memory.ProjectKey(filter.Project), teams)
	notes, err := pgx.CollectRows(rows, toNote)
	if err != nil {
		return nil, fmt.Errorf("listing the notes: %w", err)
	}
	return notes, nil
}

// Scopes lists every author's shared projects that have a note.
func (s *Store) Scopes(ctx context.Context, teams []string) ([]memory.Scope, error) {
	rows, _ := s.pool.Query(ctx, `SELECT f.user_id, m.display_name, f.project FROM (SELECT DISTINCT user_id, project FROM observation) f JOIN member m
		USING (user_id) WHERE EXISTS (SELECT FROM feed($1) o WHERE o.user_id = f.user_id AND o.project = f.project) ORDER BY 2, 3`, teams)
	scopes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[memory.Scope])
	if err != nil {
		return nil, fmt.Errorf("listing the projects: %w", err)
	}
	return scopes, nil
}

// Board returns every shared work list as it stands now.
func (s *Store) Board(ctx context.Context, teams []string) ([]*memory.List, error) {
	rows, _ := s.pool.Query(ctx, `
		SELECT id, user_id, display_name, project, list_name, fields, created_at FROM work_feed($1) ORDER BY created_at, id`, teams)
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
