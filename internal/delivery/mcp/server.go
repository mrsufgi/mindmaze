// Package mcp lets agents read the notes shared with their teams.
package mcp

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"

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

var errInternal = errors.New("internal error")

type delivery struct {
	store *postgres.Store
	log   *zap.Logger
}

// New serves the read-only MCP endpoint and invite redemption.
func New(store *postgres.Store, log *zap.Logger) http.Handler {
	d := delivery{store: store, log: log}
	server := sdk.NewServer(&sdk.Implementation{Name: "mindmaze", Version: "1"}, &sdk.ServerOptions{
		// The tools never change. Without this a client keeps a connection open to hear of it.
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
	handler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true,
		// The reverse proxy passes the public Host. Each request must carry a secret bearer token.
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        1 << 20,
		// A search stops when whoever asked is gone.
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
