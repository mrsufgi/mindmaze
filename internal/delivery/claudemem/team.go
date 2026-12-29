package claudemem

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/mrsufgi/mindmaze/internal/domain/memory"
	"github.com/mrsufgi/mindmaze/internal/gateway/postgres"
)

const (
	// claude-mem cuts longer texts.
	answerUnits = 8000
	briefUnits  = 2500

	notesPerPage = 50
	// seatLimit is there because the client shows one. Seats are free.
	seatLimit = 1000
)

type teamList struct {
	Teams []teamStatus `json:"teams"`
}

type teamStatus struct {
	memory.Team
	Broadcasting bool `json:"broadcasting"`
	// Projects is null when every project is shared.
	Projects  *[]string `json:"projects"`
	Role      string    `json:"role"`
	SeatLimit int       `json:"seat_limit"`
	SeatsUsed int       `json:"seats_used"`
}

// status also answers someone who left: they are in no team.
func (s *Server) status(r *http.Request) (any, error) {
	member, err := s.authenticate(r)
	if err != nil {
		return nil, err
	}
	status, err := s.store.Status(r.Context(), member.ID)
	if err != nil {
		return nil, err
	}
	answer := teamList{}
	for _, row := range status {
		team := teamStatus{Team: row.Team, Broadcasting: len(row.Projects) > 0, Projects: &row.Projects, Role: member.Role, SeatLimit: seatLimit, SeatsUsed: row.Seats}
		if slices.Contains(row.Projects, memory.AllProjects) {
			team.Projects = nil
		}
		answer.Teams = append(answer.Teams, team)
	}
	return answer, nil
}

func (s *Server) brief(ctx context.Context, in input) (any, error) {
	key := memory.ProjectKey(in.params.Get("project"))
	notes, err := s.store.Recent(ctx, in.teams, in.member.ID, key)
	if err != nil {
		return nil, err
	}
	return map[string]any{"projectKey": key, "team": in.team, "text": memory.Brief(notes, briefUnits)}, nil
}

type searchResult struct {
	Author     string `json:"author"`
	ID         string `json:"id"`
	ObservedAt string `json:"observedAt"`
	Project    string `json:"project"`
	Title      string `json:"title"`
	Type       string `json:"type"`
}

func (s *Server) search(ctx context.Context, in input) (any, error) {
	asked, err := decode[struct {
		Query string  `json:"query"`
		Limit float64 `json:"limit"`
	}](in.body)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(asked.Query) == "" {
		return nil, refuse(http.StatusBadRequest, "query_required")
	}
	limit := int(min(max(cmp.Or(asked.Limit, 10), 1), 50))
	answer, err := s.store.Ask(ctx, in.teams, asked.Query, limit)
	if err != nil {
		return nil, err
	}
	answer.Site = s.publicURL
	results := make([]searchResult, 0, len(answer.Notes))
	for i := range answer.Notes {
		note := &answer.Notes[i]
		results = append(results, searchResult{
			Author: note.Author, ID: note.ID, ObservedAt: timestamp(note.WrittenAt), Project: note.Project,
			Title: note.Title, Type: note.Type,
		})
	}
	return map[string]any{"results": results, "text": answer.Text(answerUnits)}, nil
}

type sharedNote struct {
	Author     string  `json:"author"`
	AuthorID   string  `json:"authorId"`
	ID         string  `json:"id"`
	Narrative  *string `json:"narrative"`
	ObservedAt string  `json:"observedAt"`
	Project    string  `json:"project"`
	Title      string  `json:"title"`
}

func toSharedNote(note *memory.Note) sharedNote {
	shared := sharedNote{
		Author: note.Author, AuthorID: note.AuthorID, ID: note.ID, ObservedAt: timestamp(note.WrittenAt),
		Project: note.Project, Title: note.Title,
	}
	if note.Narrative != "" {
		shared.Narrative = &note.Narrative
	}
	return shared
}

type scope struct {
	AuthorID string `json:"authorId"`
	Author   string `json:"author"`
	Project  string `json:"project"`
}

func (s *Server) memories(ctx context.Context, in input) (any, error) {
	if in.params.Get("id") != "" {
		id, ok := noteID(in.params, "id")
		if !ok {
			return nil, memory.ErrNotFound
		}
		note, err := s.store.Note(ctx, in.teams, id)
		if err != nil {
			return nil, err
		}
		return toSharedNote(&note), nil
	}
	before, _ := noteID(in.params, "before")
	notes, err := s.store.Notes(ctx, in.teams, postgres.Filter{
		AuthorID: in.params.Get("author"), Project: in.params.Get("project"), Words: in.params.Get("query"), Before: before,
	}, notesPerPage+1)
	if err != nil {
		return nil, err
	}
	projects, err := s.store.Scopes(ctx, in.teams)
	if err != nil {
		return nil, err
	}
	answer := struct {
		Memories []sharedNote `json:"memories"`
		Next     *string      `json:"next"`
		Scopes   []scope      `json:"scopes"`
	}{}
	for i := range notes[:min(len(notes), notesPerPage)] {
		answer.Memories = append(answer.Memories, toSharedNote(&notes[i]))
	}
	if len(notes) > notesPerPage {
		answer.Next = &notes[notesPerPage-1].ID
	}
	for _, project := range projects {
		answer.Scopes = append(answer.Scopes, scope(project))
	}
	return answer, nil
}

func noteID(params url.Values, name string) (int64, bool) {
	id, err := strconv.ParseInt(params.Get(name), 10, 64)
	return id, err == nil && id > 0
}

type boardTask struct {
	// Details is a list of pairs, as an object would lose their order.
	Details      [][2]any `json:"details"`
	FindingIDs   []int64  `json:"finding_ids"`
	LatestFeedID int64    `json:"latest_feed_id"`
	Name         string   `json:"name"`
	Status       *string  `json:"status"`
	UpdatedAt    string   `json:"updated_at"`
}

type boardList struct {
	Closed          bool        `json:"closed"`
	ClosedTaskCount int         `json:"closed_task_count"`
	DisplayName     string      `json:"display_name"`
	LastWrittenAt   string      `json:"last_written_at"`
	Name            string      `json:"name"`
	Project         string      `json:"project"`
	State           [][2]any    `json:"state"`
	StateUpdatedAt  *string     `json:"state_updated_at"`
	Tasks           []boardTask `json:"tasks"`
	UserID          string      `json:"user_id"`
}

func (s *Server) board(ctx context.Context, in input) (any, error) {
	lists, err := s.store.Board(ctx, in.teams)
	if err != nil {
		return nil, err
	}
	shown := make([]boardList, 0, len(lists))
	for _, list := range lists {
		shown = append(shown, toBoardList(list))
	}
	return map[string]any{"findings": []any{}, "lists": shown}, nil
}

func toBoardList(list *memory.List) boardList {
	shown := boardList{
		Closed: list.State.Get(memory.TaskStatus) == "done", DisplayName: list.Author, LastWrittenAt: timestamp(list.WrittenAt),
		Name: list.Name, Project: list.Project, State: pairs(list.State), UserID: list.AuthorID,
	}
	if !list.StateAt.IsZero() {
		shown.StateUpdatedAt = new(timestamp(list.StateAt))
	}
	for _, task := range list.Tasks {
		if !task.Open() {
			shown.ClosedTaskCount++
			continue
		}
		details := slices.DeleteFunc(slices.Clone(task.Details), func(f memory.Field) bool { return f.Name == memory.TaskStatus })
		item := boardTask{
			Details: pairs(details), LatestFeedID: task.LastEntry, Name: task.Name, UpdatedAt: timestamp(task.WrittenAt),
		}
		if status := task.Status(); status != "" {
			item.Status = &status
		}
		shown.Tasks = append(shown.Tasks, item)
	}
	return shown
}

func pairs(fields memory.Fields) [][2]any {
	list := make([][2]any, 0, len(fields))
	for _, field := range fields {
		list = append(list, [2]any{field.Name, field.Value})
	}
	return list
}

var done = map[string]bool{"ok": true}

func (s *Server) membership(ctx context.Context, in input) (any, error) {
	asked, err := decode[struct {
		Broadcasting *bool          `json:"broadcasting"`
		Projects     jsontext.Value `json:"projects"`
	}](in.body)
	if err != nil {
		return nil, err
	}
	if asked.Broadcasting == nil {
		return nil, refuse(http.StatusBadRequest, "broadcasting_required")
	}
	keys, err := projectKeys(asked.Projects)
	if err != nil {
		return nil, err
	}
	if !*asked.Broadcasting {
		keys = []string{}
	}
	return done, s.store.SetShares(ctx, in.member.ID, in.team.ID, keys)
}

// projectKeys reads which projects to share. Only null means all of them: a list that was left out, or the name "*",
// is refused so that nobody shares everything by mistake.
func projectKeys(projects jsontext.Value) ([]string, error) {
	if projects == nil {
		return nil, refuse(http.StatusBadRequest, "projects_required")
	}
	if projects.Kind() == jsontext.KindNull {
		return []string{memory.AllProjects}, nil
	}
	names, err := decode[[]string](projects)
	if err != nil {
		return nil, refuse(http.StatusBadRequest, "projects_required")
	}
	keys := make([]string, 0, len(names))
	for _, name := range names {
		key := memory.ProjectKey(name)
		if key == "" || key == memory.AllProjects {
			return nil, refuse(http.StatusBadRequest, "bad_project")
		}
		keys = append(keys, key)
	}
	return keys, nil
}

func (s *Server) backfill(ctx context.Context, in input) (any, error) {
	asked, err := decode[struct {
		Days int `json:"days"`
	}](in.body)
	if err != nil {
		return nil, err
	}
	if asked.Days < 1 || asked.Days > 90 {
		return nil, refuse(http.StatusBadRequest, "bad_days")
	}
	run, err := s.store.ShareOlder(ctx, in.member.ID, in.team.ID, asked.Days)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"copied": run.Copied, "ok": true, "run_id": run.RunID, "since": timestamp(run.Since),
		"truncated": false, "until": timestamp(run.Until),
	}, nil
}

func (s *Server) leave(ctx context.Context, in input) (any, error) {
	return done, s.store.Leave(ctx, in.member.ID, in.team.ID)
}
