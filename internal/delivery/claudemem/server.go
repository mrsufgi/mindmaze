// Package claudemem answers the calls of the claude-mem client and of its sync service. Neither is a public API:
// the contract test runs both against this package.
package claudemem

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/mrsufgi/mindmaze/internal/domain/memory"
	"github.com/mrsufgi/mindmaze/internal/gateway/postgres"
)

const (
	// The sync service sends pages of at most 4 MB.
	maxPageBytes = 8 << 20
	maxBodyBytes = 1 << 20
	// maxPairingBytes is small because anyone can start a pairing.
	maxPairingBytes = 16 << 10
)

// Server is the HTTP side of one team.
type Server struct {
	store           *postgres.Store
	team            memory.Team
	publicURL       string
	projectorSecret string
	loginHeader     string
	pairings        pairings
	log             *zap.Logger
}

// New makes the server of a team. Whoever knows projectorSecret can write notes in anyone's name. Whoever can set
// loginHeader can read as anyone, so the proxy in front must remove it from what it passes on.
func New(store *postgres.Store, team memory.Team, publicURL, projectorSecret, loginHeader string, log *zap.Logger) *Server {
	return &Server{store: store, team: team, publicURL: publicURL, projectorSecret: projectorSecret, loginHeader: loginHeader, log: log}
}

// Handler routes every call.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /healthz", s.reply(func(*http.Request) (any, error) { return map[string]bool{"ok": true}, nil }))
	mux.Handle("GET /internal/verify", s.reply(s.verify))
	mux.Handle("POST /internal/project", s.reply(s.applyPage))
	mux.Handle("POST /api/installer/oauth/start", s.reply(s.startPairing))
	mux.Handle("POST /api/pro/trial/poll", s.reply(s.finishPairing))
	mux.Handle("GET /api/teambrain/cli/status", withHeader("X-CMEM-Team-Brief", "scoped-v1", s.reply(s.status)))
	mux.Handle("GET /api/teambrain/brief", s.teamCall(s.brief))
	mux.Handle("GET /api/teambrain/cli/board", s.teamCall(s.board))
	mux.Handle("GET /api/teambrain/cli/memories", s.teamCall(s.memories))
	mux.Handle("POST /api/teambrain/cli/backfill", s.teamCall(oneTeam(s.backfill)))
	mux.Handle("POST /api/teambrain/cli/leave", s.teamCall(oneTeam(s.leave)))
	mux.Handle("POST /api/teambrain/cli/membership", s.teamCall(oneTeam(s.membership)))
	mux.Handle("POST /api/teambrain/search", s.teamCall(s.search))
	mux.Handle("POST /api/observation-media", s.reply(s.savePicture))
	mux.Handle("GET /api/observation-media/{id}", s.reply(s.describePicture))
	mux.Handle("GET /api/observation-media/{id}/{variant}", s.showPicture(s.ownPictureCopy))
	mux.Handle("DELETE /api/observation-media/{id}", s.reply(s.deletePicture))
	mux.Handle("GET "+memory.PicturePath+"{id}", s.showPicture(s.teamPicture))
	return mux
}

// refusalError is an answer with a status other than 200.
type refusalError struct {
	status int
	body   any
}

func (e refusalError) Error() string { return http.StatusText(e.status) }

func refuse(status int, code string) refusalError {
	return refusalError{status, map[string]string{"code": code, "error": code}}
}

// reply sends what a call returns, or its error, as JSON.
func (s *Server) reply(call func(*http.Request) (any, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := call(r)
		status := http.StatusOK
		if err != nil {
			refused := s.toRefusal(r, err)
			status, body = refused.status, refused.body
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if err = json.MarshalWrite(w, body); err != nil {
			s.log.Warn("answer_not_sent", zap.String("path", r.URL.Path), zap.String("error", postgres.ErrorCode(err)))
		}
	})
}

func (s *Server) toRefusal(r *http.Request, err error) refusalError {
	if refused, ok := errors.AsType[refusalError](err); ok {
		return refused
	}
	switch {
	case errors.Is(err, memory.ErrUnauthorized):
		return refuse(http.StatusUnauthorized, "unauthorized")
	case errors.Is(err, memory.ErrNotMember):
		return refuse(http.StatusNotFound, "not_a_member")
	case errors.Is(err, memory.ErrNotFound):
		return refuse(http.StatusNotFound, "not_found")
	case errors.Is(err, memory.ErrNotSharing):
		return refuse(http.StatusConflict, "not_sharing")
	case errors.Is(err, memory.ErrGap):
		return refuse(http.StatusConflict, "checkpoint_gap")
	}
	level := zap.ErrorLevel
	if errors.Is(err, context.Canceled) { // The client stopped waiting.
		level = zap.WarnLevel
	}
	s.log.Log(level, "error", zap.String("path", r.URL.Path), zap.String("error", postgres.ErrorCode(err)))
	return refuse(http.StatusInternalServerError, "internal")
}

// decode reads a JSON body. A client can send half a surrogate pair, which becomes a replacement character.
func decode[T any](body []byte) (T, error) {
	var value T
	if err := json.Unmarshal(body, &value, jsontext.AllowInvalidUTF8(true)); err != nil {
		return value, refuse(http.StatusBadRequest, "bad_json")
	}
	return value, nil
}

func read(r *http.Request, limit int64) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, limit))
	if err != nil {
		return nil, refuse(http.StatusBadRequest, "bad_body")
	}
	return body, nil
}

func (s *Server) authenticate(r *http.Request) (memory.Member, error) {
	token, memberID := bearer(r), strings.TrimSpace(r.Header.Get("X-User-Id"))
	if token == "" || memberID == "" || !utf8.ValidString(memberID) {
		return memory.Member{}, memory.ErrUnauthorized
	}
	return s.store.Authenticate(r.Context(), memberID, token)
}

func bearer(r *http.Request) string {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(token)
}

// verify tells the sync service whose token it was given.
func (s *Server) verify(r *http.Request) (any, error) {
	member, err := s.authenticate(r)
	if err != nil {
		return nil, err
	}
	if len(member.Teams) == 0 {
		return nil, memory.ErrUnauthorized
	}
	return map[string]string{"userId": member.ID}, nil
}

// input is what a member sends with a call about the team.
type input struct {
	member memory.Member
	team   memory.Team
	teams  []string
	params url.Values
	body   []byte
}

// teamCall checks the requested team and passes the teams the member may read.
func (s *Server) teamCall(call func(context.Context, input) (any, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.reply(func(r *http.Request) (any, error) {
			member, err := s.authenticate(r)
			if err != nil {
				return nil, err
			}
			in := input{member: member, params: r.URL.Query(), body: []byte("{}")}
			if r.Method == http.MethodPost {
				if in.body, err = read(r, maxBodyBytes); err != nil {
					return nil, err
				}
			}
			asked, err := decode[struct {
				TeamID string `json:"team_id"`
			}](in.body)
			if err != nil {
				return nil, err
			}
			named := in.params.Get("team_id")
			if named != "" && asked.TeamID != "" && named != asked.TeamID {
				return nil, refuse(http.StatusBadRequest, "team_required")
			}
			asked.TeamID = cmp.Or(named, asked.TeamID)
			selected := slices.DeleteFunc(slices.Clone(member.Teams), func(t memory.Team) bool {
				return asked.TeamID != "" && t.ID != asked.TeamID
			})
			switch len(selected) {
			case 0:
				return nil, memory.ErrNotMember
			case 1:
				w.Header().Set("X-Cmem-Team-Id", selected[0].ID)
			}
			in.team = selected[0]
			for _, t := range selected {
				in.teams = append(in.teams, t.ID)
			}
			return call(r.Context(), in)
		}).ServeHTTP(w, r)
	})
}

// oneTeam refuses a change that does not say which of the member's teams it is for: a guess could share with the wrong
// people.
func oneTeam(call func(context.Context, input) (any, error)) func(context.Context, input) (any, error) {
	return func(ctx context.Context, in input) (any, error) {
		if len(in.teams) > 1 {
			return nil, refuse(http.StatusBadRequest, "team_required")
		}
		return call(ctx, in)
	}
}

func withHeader(name, value string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(name, value)
		next.ServeHTTP(w, r)
	})
}

func timestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
