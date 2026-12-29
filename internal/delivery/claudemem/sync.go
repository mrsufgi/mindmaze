package claudemem

import (
	"cmp"
	"crypto/subtle"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/mrsufgi/mindmaze/internal/domain/memory"
)

// page is how the sync service sends a run of one member's operations.
type page struct {
	MemberID string `json:"user_id"`
	Epoch    string `json:"epoch"`
	After    int64  `json:"from_seq_exclusive,string"`
	Through  int64  `json:"through_seq,string"`
	Ops      []struct {
		Seq  int64  `json:"seq,string"`
		Body string `json:"body"`
	} `json:"ops"`
}

// operation is the body of one. Only one of Payload and Mutation is set.
type operation struct {
	Kind     string    `json:"kind"`
	ID       string    `json:"id"`
	Deleted  bool      `json:"deleted"`
	Payload  *payload  `json:"payload"`
	Mutation *mutation `json:"mutation"`
}

// payload holds what is kept of a note or of a write to a work list.
type payload struct {
	CreatedAt     int64          `json:"created_at_epoch,string"`
	SessionID     string         `json:"memory_session_id"`
	Project       string         `json:"project"`
	MergedInto    string         `json:"merged_into_project"`
	Type          string         `json:"type"`
	Title         string         `json:"title"`
	Subtitle      string         `json:"subtitle"`
	Narrative     string         `json:"narrative"`
	Facts         []string       `json:"facts"`
	FilesRead     []string       `json:"files_read"`
	FilesModified []string       `json:"files_modified"`
	ListName      string         `json:"list_name"`
	Fields        map[string]any `json:"fields"`
	Metadata      struct {
		Media struct {
			Attachments []struct {
				ID string `json:"id"`
			} `json:"attachments"`
		} `json:"cmem_media_v1"`
	} `json:"metadata"`
}

type mutation struct {
	Op     string         `json:"op"`
	Where  mutationWhere  `json:"where"`
	Fields mutationFields `json:"fields"`
}

type mutationWhere struct {
	SessionID   string `json:"memory_session_id"`
	Project     string `json:"project"`
	NotMergedIn bool   `json:"merged_into_project_is_null"`
}

type mutationFields struct {
	Project    string `json:"project"`
	MergedInto string `json:"merged_into_project"`
}

// applyPage saves the notes the sync service passes on.
func (s *Server) applyPage(r *http.Request) (any, error) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.projectorSecret)) != 1 {
		return nil, memory.ErrUnauthorized
	}
	body, err := read(r, maxPageBytes)
	if err != nil {
		return nil, err
	}
	sent, err := decode[page](body)
	if err != nil {
		return nil, err
	}
	changes := make([]memory.Change, 0, len(sent.Ops))
	for _, op := range sent.Ops {
		change, malformed := toChange(op.Body)
		if malformed != nil {
			s.skipped(sent.MemberID, op.Seq, "malformed")
			continue
		}
		change.Seq = op.Seq
		changes = append(changes, change)
	}
	refused, err := s.store.Apply(r.Context(), memory.Page{
		MemberID: sent.MemberID, Epoch: sent.Epoch, After: sent.After, Through: sent.Through, Changes: changes,
	})
	if err != nil {
		return nil, err
	}
	for _, change := range refused {
		s.skipped(sent.MemberID, change.Seq, change.Code)
	}
	return struct {
		Epoch    string `json:"epoch"`
		Through  int64  `json:"projected_through_seq,string"`
		Protocol int    `json:"protocol_version"`
	}{sent.Epoch, sent.Through, 1}, nil
}

func (s *Server) skipped(memberID string, seq int64, reason string) {
	s.log.Warn("op_skipped", zap.String("user", memberID), zap.Int64("seq", seq), zap.String("error", reason))
}

var errMalformed = errors.New("malformed operation")

// jsonEscape matches one escape in JSON text, so that an escaped backslash is not read as the start of another.
var jsonEscape = regexp.MustCompile(`\\(?:u[0-9a-fA-F]{4}|[^u])`)

// withoutNUL drops the character that Postgres text cannot hold.
func withoutNUL(text string) string {
	if !strings.Contains(text, `\u0000`) {
		return text
	}
	return jsonEscape.ReplaceAllStringFunc(text, func(escape string) string {
		if escape == `\u0000` {
			return ""
		}
		return escape
	})
}

// toChange keeps notes and work lists only: prompts and summaries never reach the database.
func toChange(body string) (memory.Change, error) {
	op, err := decode[operation]([]byte(withoutNUL(body)))
	if err != nil {
		return memory.Change{}, errMalformed
	}
	switch {
	case op.Kind == "mutation" && op.Mutation != nil && op.Mutation.Op == "remap_project":
		from := memory.MoveFrom(op.Mutation.Where)
		if from == (memory.MoveFrom{}) {
			return memory.Change{}, errMalformed
		}
		return memory.Change{Move: &memory.Move{From: from, To: memory.MoveTo(op.Mutation.Fields)}}, nil
	case op.Kind == "observation" && op.Deleted:
		return memory.Change{DeleteNote: op.ID}, nil
	case op.Kind == "work_state" && op.Deleted:
		return memory.Change{DeleteEntry: op.ID}, nil
	case op.Kind == "observation":
		return toNote(op)
	case op.Kind == "work_state":
		return toEntry(op)
	}
	return memory.Change{}, nil
}

func toNote(op operation) (memory.Change, error) {
	if err := op.check(); err != nil {
		return memory.Change{}, err
	}
	sent := op.Payload
	var pictures []string
	for _, attached := range sent.Metadata.Media.Attachments {
		pictures = append(pictures, attached.ID)
	}
	title := cmp.Or(sent.Title, sent.Subtitle, "(untitled)")
	return memory.Change{SaveNote: &memory.Draft{
		DocID:      op.ID,
		SessionID:  sent.SessionID,
		Project:    sent.Project,
		MergedInto: sent.MergedInto,
		Type:       cmp.Or(sent.Type, "discovery"),
		Title:      title,
		Subtitle:   sent.Subtitle,
		Narrative:  sent.Narrative,
		Facts:      sent.Facts,
		Files:      memory.CleanFiles(slices.Concat(sent.FilesRead, sent.FilesModified)),
		Pictures:   pictures,
		Words:      memory.SearchWords(append([]string{title, sent.Subtitle, sent.Narrative}, sent.Facts...)...),
		WrittenAt:  time.UnixMilli(sent.CreatedAt),
	}}, nil
}

// claude-mem keeps lists of its own beside a person's to-do lists. They quote prompts and hold personal rules, so
// they never leave their owner.
var privateList = regexp.MustCompile(
	`(?s)^(?:my-focus|my-rules|agent-lifecycle|owner-goals(?:/.*)?|top-of-mind:.*|__my_work_v\d+:.*)$`)

func toEntry(op operation) (memory.Change, error) {
	if err := op.check(); err != nil {
		return memory.Change{}, err
	}
	sent := op.Payload
	if privateList.MatchString(sent.ListName) {
		return memory.Change{}, nil
	}
	return memory.Change{SaveEntry: &memory.EntryDraft{
		DocID: op.ID, Project: sent.Project, List: sent.ListName, Fields: sent.Fields, WrittenAt: time.UnixMilli(sent.CreatedAt),
	}}, nil
}

// lastMillisecond is the end of the year 9999. The sync service lets any 64-bit number through as a time.
const lastMillisecond = 253_402_300_799_999

// check refuses what the client never writes: Go would read a missing or null field as an empty one.
func (op operation) check() error {
	if op.ID == "" || op.Payload == nil || op.Payload.Project == "" || op.Payload.CreatedAt > lastMillisecond {
		return errMalformed
	}
	return nil
}
