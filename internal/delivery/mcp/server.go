// Package mcp lets agents send notes and read those shared with their teams.
package mcp

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"

	"github.com/mrsufgi/mindmaze/internal/domain/memory"
	"github.com/mrsufgi/mindmaze/internal/gateway/postgres"
)

type searchInput struct {
	Query string `json:"query"`
	Limit int    `json:"limit"`
}

type saveInput struct {
	ID        string   `json:"id,omitempty"`
	Project   string   `json:"project"`
	Title     string   `json:"title"`
	Narrative string   `json:"narrative,omitempty"`
	Type      string   `json:"type,omitempty"`
	Files     []string `json:"files,omitempty"`
	WrittenAt string   `json:"written_at,omitempty"`
}

type forgetInput struct {
	ID string `json:"id"`
}

const (
	stringType = "string"
	objectType = "object"
	// printable has no control characters. The reply repeats an id on a line of its own.
	printable = `^[^\x00-\x1f\x7f]+$`
)

var errInternal = errors.New("internal error")

type delivery struct {
	store     *postgres.Store
	publicURL string
	log       *zap.Logger
}

// New serves the MCP endpoint and invite redemption.
func New(store *postgres.Store, publicURL string, log *zap.Logger) http.Handler {
	d := delivery{store: store, publicURL: publicURL, log: log}
	server := sdk.NewServer(&sdk.Implementation{Name: "mindmaze", Version: "1"}, &sdk.ServerOptions{
		// The list of tools never changes while the server runs.
		Capabilities: &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{}},
	})
	sdk.AddTool(server, &sdk.Tool{
		Name:        "team_search",
		Description: "Search your teams' shared notes by words or meaning. Use a person's name, file:path, since:7d, type:decision or note:123 to narrow the answer or open a note.",
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: &jsonschema.Schema{
			Type: "object", Required: []string{"query"},
			Properties: map[string]*jsonschema.Schema{
				"query": {Type: "string", MaxLength: new(500)},
				"limit": {Type: "integer", Minimum: new(float64(1)), Maximum: new(float64(50)), Default: []byte("10")},
			},
		},
	}, d.search)
	sdk.AddTool(server, &sdk.Tool{
		Name:        "team_save",
		Description: "Send a note with a project and title, optional narrative, type (default note), files (paths) and written_at (RFC 3339, default now). Share the project before teammates can read it. Supply your own id to replace the note on subsequent calls; it keeps its original time. Without an id one is generated.",
		Annotations: &sdk.ToolAnnotations{},
		InputSchema: &jsonschema.Schema{
			Type: objectType, Required: []string{"project", "title"}, AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}},
			Properties: map[string]*jsonschema.Schema{
				"project": {Type: stringType, MaxLength: new(200), Pattern: printable}, "title": {Type: stringType, MinLength: new(1)},
				"id": {Type: stringType, MaxLength: new(200), Pattern: printable}, "narrative": {Type: stringType}, "type": {Type: stringType, MaxLength: new(100)},
				"files": {Type: "array", Items: &jsonschema.Schema{Type: stringType}}, "written_at": {Type: stringType, Format: "date-time"},
			}}}, d.save)
	sdk.AddTool(server, &sdk.Tool{
		Name: "team_forget", Description: "Delete your own sent note by the id you supplied to team_save or received from it.",
		Annotations: &sdk.ToolAnnotations{DestructiveHint: new(true)},
		InputSchema: &jsonschema.Schema{Type: objectType, Required: []string{"id"}, AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}},
			Properties: map[string]*jsonschema.Schema{"id": {Type: stringType, MaxLength: new(200), Pattern: printable}}},
	}, d.forget)
	handler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true,
		// The reverse proxy passes the public Host. Each request must carry a secret bearer token.
		DisableLocalhostProtection:   true,
		MaxRequestBodyBytes:          1 << 20,
		PropagateRequestCancellation: true,
	})
	verify := auth.RequireBearerToken(d.verify, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})
	mux := http.NewServeMux()
	mux.Handle("/api/mcp", verify(handler))
	mux.HandleFunc("POST /api/join", d.join)
	// A web page that got hold of an invite must not use it up from a teammate's browser.
	return http.NewCrossOriginProtection().Handler(mux)
}

func (d delivery) search(ctx context.Context, req *sdk.CallToolRequest, in searchInput) (*sdk.CallToolResult, any, error) {
	teams, ok := req.Extra.TokenInfo.Extra["teams"].([]string)
	if !ok {
		return nil, nil, errInternal
	}
	answer, err := d.store.Ask(ctx, teams, in.Query, in.Limit)
	if err != nil {
		d.log.Error("error", zap.String("path", "/api/mcp"), zap.String("error", postgres.ErrorCode(err)))
		return nil, nil, errInternal
	}
	answer.Site = d.publicURL
	text := answer.Text(8000)
	if text == "" {
		text = "Nothing found."
	}
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}}, nil, nil
}

func (d delivery) verify(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	member, err := d.store.Authenticate(ctx, "", token)
	if errors.Is(err, memory.ErrUnauthorized) {
		return nil, auth.ErrInvalidToken
	}
	if err != nil {
		d.log.Error("error", zap.String("path", "/api/mcp"), zap.String("error", postgres.ErrorCode(err)))
		return nil, errInternal
	}
	if len(member.Teams) == 0 {
		return nil, auth.ErrInvalidToken
	}
	teams := make([]string, 0, len(member.Teams))
	for _, team := range member.Teams {
		teams = append(teams, team.ID)
	}
	return &auth.TokenInfo{UserID: member.ID, Extra: map[string]any{"teams": teams}}, nil
}

func (d delivery) join(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	var asked struct {
		Invite string `json:"invite"`
	}
	if err != nil || json.Unmarshal(body, &asked) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	token := "mindmaze_" + rand.Text()
	memberID, err := d.store.Join(r.Context(), asked.Invite, token)
	if errors.Is(err, memory.ErrInvite) {
		http.Error(w, "invite invalid", http.StatusGone)
		return
	}
	if err != nil {
		d.log.Error("error", zap.String("path", "/api/join"), zap.String("error", postgres.ErrorCode(err)))
		http.Error(w, errInternal.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err = json.MarshalWrite(w, map[string]string{"token": token, "user_id": memberID}); err != nil {
		d.log.Warn("answer_not_sent", zap.String("path", "/api/join"), zap.String("error", postgres.ErrorCode(err)))
	}
}

func (d delivery) save(ctx context.Context, req *sdk.CallToolRequest, in saveInput) (*sdk.CallToolResult, any, error) {
	for _, value := range []*string{&in.Title, &in.Narrative, &in.Type} {
		*value = strings.ReplaceAll(*value, "\x00", "")
	}
	if key := memory.ProjectKey(in.Project); key == "" || key == memory.AllProjects {
		return nil, nil, errors.New("invalid project")
	}
	if strings.TrimSpace(in.Title) == "" {
		return nil, nil, errors.New("title required")
	}
	written := time.Now()
	if in.WrittenAt != "" {
		var err error
		written, err = time.Parse(time.RFC3339, in.WrittenAt)
		if err != nil {
			return nil, nil, errors.New("invalid written_at")
		}
	}
	id := cmp.Or(in.ID, rand.Text())
	for i, file := range in.Files {
		in.Files[i] = strings.ReplaceAll(file, "\x00", "")
	}
	note := memory.Draft{
		DocID: id, Project: in.Project, Title: in.Title, Narrative: in.Narrative, Type: cmp.Or(in.Type, "note"),
		Files: memory.CleanFiles(in.Files), WrittenAt: written, Words: memory.SearchWords(in.Title, in.Narrative),
	}
	teams, err := d.store.SaveSent(ctx, req.Extra.TokenInfo.UserID, note)
	if err != nil {
		d.log.Error("error", zap.String("path", "/api/mcp"), zap.String("error", postgres.ErrorCode(err)))
		return nil, nil, errInternal
	}
	message := "Nobody can read this note because it is not shared."
	if len(teams) > 0 {
		message = "Shared with " + strings.Join(teams, ", ")
	}
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: fmt.Sprintf("id: %s\n%s", id, message)}}}, nil, nil
}

func (d delivery) forget(ctx context.Context, req *sdk.CallToolRequest, in forgetInput) (*sdk.CallToolResult, any, error) {
	err := d.store.ForgetSent(ctx, req.Extra.TokenInfo.UserID, in.ID)
	if errors.Is(err, memory.ErrNotFound) {
		return nil, nil, errors.New("no such note")
	}
	if err != nil {
		d.log.Error("error", zap.String("path", "/api/mcp"), zap.String("error", postgres.ErrorCode(err)))
		return nil, nil, errInternal
	}
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "Forgotten."}}}, nil, nil
}
