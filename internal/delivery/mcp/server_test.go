package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"

	delivery "github.com/mrsufgi/mindmaze/internal/delivery/mcp"
	"github.com/mrsufgi/mindmaze/internal/domain/memory"
	"github.com/mrsufgi/mindmaze/internal/gateway/embedding"
	"github.com/mrsufgi/mindmaze/internal/gateway/postgres"
)

type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	r.Host = "memory.example"
	return http.DefaultTransport.RoundTrip(r)
}

type hub struct {
	store  *postgres.Store
	db     *pgx.Conn
	url    string
	teamID string
}

func newHub(t *testing.T) *hub {
	t.Helper()
	return newHubWith(t, nil)
}

func newHubWith(t *testing.T, model postgres.Model) *hub {
	t.Helper()
	address := os.Getenv("TEST_DATABASE_URL")
	if address == "" {
		if testing.Short() {
			t.Skip("needs TEST_DATABASE_URL")
		}
		t.Fatal("set TEST_DATABASE_URL")
	}
	ctx := t.Context()
	admin, err := pgx.Connect(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("mindmaze_mcp_%d", time.Now().UnixNano())
	if _, err = admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.WithoutCancel(ctx), "DROP DATABASE "+name+" WITH (FORCE)")
		_ = admin.Close(context.WithoutCancel(ctx))
	})
	dbURL, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	dbURL.Path = "/" + name
	store, err := postgres.Open(ctx, dbURL.String(), model)
	if err != nil {
		t.Fatal(err)
	}
	team, err := store.Migrate(ctx, "Company")
	if err != nil {
		t.Fatal(err)
	}
	db, err := pgx.Connect(ctx, dbURL.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(context.WithoutCancel(ctx)) })
	for _, m := range []memory.Member{{ID: "dana", Name: "Dana", Role: "owner"}, {ID: "omar", Name: "Omar", Role: "member"}, {ID: "ivy", Name: "Ivy", Role: "member"}} {
		if err = store.Invite(ctx, m, "invite "+m.ID); err != nil {
			t.Fatal(err)
		}
		if _, err = store.Join(ctx, "invite "+m.ID, "token-"+m.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err = store.Add(ctx, "Pottery", []string{"ivy"}); err != nil {
		t.Fatal(err)
	}
	if err = store.Remove(ctx, "Company", "ivy"); err != nil {
		t.Fatal(err)
	}
	if err = store.SetShares(ctx, "dana", team.ID, []string{"pottery"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = store.OpenOlder(ctx, "dana", "Company"); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Apply(ctx, memory.Page{MemberID: "dana", Epoch: "1", Through: 1, Changes: []memory.Change{{Seq: 1, SaveNote: &memory.Draft{DocID: "observation:a", Project: "pottery", Type: "decision", Title: "Glaze the bowl", Words: "Glaze the bowl", WrittenAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}}}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(delivery.New(store, "https://memory.example", zap.NewNop()))
	t.Cleanup(server.Close)
	return &hub{store: store, db: db, url: server.URL, teamID: team.ID}
}

func (h *hub) connect(t *testing.T, token string) *sdk.ClientSession {
	t.Helper()
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &sdk.StreamableClientTransport{Endpoint: h.url + "/api/mcp", HTTPClient: &http.Client{Transport: bearerTransport{token}}, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}
func search(t *testing.T, session *sdk.ClientSession) *sdk.CallToolResult {
	t.Helper()
	result, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: "team_search", Arguments: map[string]any{"query": "glaze"}})
	if err != nil {
		t.Fatal(err)
	}
	return result
}
func TestSearchAndPublicHost(t *testing.T) {
	h := newHub(t)
	session := h.connect(t, "token-omar")
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 3 || tools.Tools[0].Name != "team_forget" || !*tools.Tools[0].Annotations.DestructiveHint || tools.Tools[0].Annotations.ReadOnlyHint ||
		tools.Tools[1].Name != "team_save" || tools.Tools[1].Annotations.ReadOnlyHint || tools.Tools[2].Name != "team_search" || !tools.Tools[2].Annotations.ReadOnlyHint ||
		session.InitializeResult().Capabilities.Tools.ListChanged {
		t.Fatal("wrong tools")
	}
	result := search(t, session)
	content, ok := result.Content[0].(*sdk.TextContent)
	if !ok || result.IsError || !strings.Contains(content.Text, "Dana:") || !strings.Contains(content.Text, "#1 2026-01-01 [decision] Glaze the bowl") {
		t.Fatalf("unexpected answer: %v", result)
	}
}

func TestOtherTeam(t *testing.T) {
	h := newHub(t)
	result := search(t, h.connect(t, "token-ivy"))
	content, ok := result.Content[0].(*sdk.TextContent)
	if !ok || content.Text != "Nothing found." || result.IsError {
		t.Fatalf("unexpected answer: %v", result)
	}
}

func TestRefusedTokens(t *testing.T) {
	h := newHub(t)
	if err := h.store.Revoke(t.Context(), "ivy"); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Leave(t.Context(), "omar", h.teamID); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"", "wrong", "token-ivy", "token-omar"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.url+"/api/mcp", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusUnauthorized {
			t.Errorf("status %d", response.StatusCode)
		}
	}
}

func TestJoinOnce(t *testing.T) {
	h := newHub(t)
	if err := h.store.Invite(t.Context(), memory.Member{ID: "omar", Name: "Omar", Role: "member"}, "join me"); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		from string
		want int
	}{{"cross-site", http.StatusForbidden}, {"", http.StatusOK}, {"", http.StatusGone}} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.url+"/api/join", strings.NewReader(`{"invite":"join me"}`))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Sec-Fetch-Site", tt.from)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != tt.want {
			t.Errorf("status %d want %d", response.StatusCode, tt.want)
		}
		if tt.want == http.StatusOK {
			var joined struct {
				Token  string `json:"token"`
				UserID string `json:"user_id"`
			}
			if err = json.NewDecoder(response.Body).Decode(&joined); err != nil {
				t.Fatal(err)
			}
			if joined.Token == "" || joined.UserID != "omar" {
				t.Fatal("invalid join result")
			}
			_ = search(t, h.connect(t, joined.Token))
		}
		_ = response.Body.Close()
	}
	if _, err := h.store.Authenticate(t.Context(), "omar", "token-omar"); err == nil {
		t.Fatal("earlier token still works")
	}
}

func TestStoreError(t *testing.T) {
	h := newHub(t)
	session := h.connect(t, "token-dana")
	if _, err := h.db.Exec(t.Context(), `ALTER TABLE share RENAME TO unavailable_share`); err != nil {
		t.Fatal(err)
	}
	result := search(t, session)
	content, ok := result.Content[0].(*sdk.TextContent)
	if !ok || !result.IsError || content.Text != "internal error" {
		t.Fatalf("unexpected error: %v", result)
	}
}

func TestSearchArguments(t *testing.T) {
	h := newHub(t)
	session := h.connect(t, "token-omar")
	for _, args := range []map[string]any{
		{"query": strings.Repeat("x", 501)},
		{"query": "glaze", "limit": 0},
		{"query": "glaze", "limit": 51},
		{"limit": 10},
	} {
		got, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: "team_search", Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if !got.IsError {
			t.Fatal("invalid arguments accepted")
		}
	}
}

func TestSendNotes(t *testing.T) {
	h := newHub(t)
	dana, omar := h.connect(t, "token-dana"), h.connect(t, "token-omar")
	if err := h.store.SetShares(t.Context(), "omar", h.teamID, []string{"pottery"}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		session *sdk.ClientSession
		tool    string
		args    map[string]any
		want    string
		failure bool
	}{
		{dana, "team_forget", map[string]any{"id": "observation:a"}, "no such note", true},
		{dana, "team_save", map[string]any{"id": "a", "project": "pottery", "title": "Wheel first", "written_at": "2026-01-02T00:00:00Z"}, "Shared with Company", false},
		{dana, "team_save", map[string]any{"id": "a", "project": "pottery", "title": "Wheel second"}, "Shared with Company", false},
		{omar, "team_forget", map[string]any{"id": "a"}, "no such note", true},
		{omar, "team_save", map[string]any{"id": "a", "project": "pottery", "title": "Omar's wheel"}, "Shared with Company", false},
		{dana, "team_search", map[string]any{"query": "Dana type:note"}, "2026-01-02 [note] Wheel second", false},
		{dana, "team_search", map[string]any{"query": "Omar type:note"}, "Omar's wheel", false},
		{omar, "team_forget", map[string]any{"id": "a"}, "Forgotten", false},
		{omar, "team_forget", map[string]any{"id": "a"}, "no such note", true},
	} {
		got, err := step.session.CallTool(t.Context(), &sdk.CallToolParams{Name: step.tool, Arguments: step.args})
		if err != nil || got.IsError != step.failure || !strings.Contains(got.Content[0].(*sdk.TextContent).Text, step.want) {
			t.Fatalf("%s: %v %v", step.tool, got, err)
		}
	}
	if _, err := h.store.Apply(t.Context(), memory.Page{MemberID: "dana", Epoch: "2", Through: 1}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"wheel", "glaze"} {
		got, err := omar.CallTool(t.Context(), &sdk.CallToolParams{Name: "team_search", Arguments: map[string]any{"query": query}})
		if err != nil || got.IsError {
			t.Fatalf("search: %v %v", got, err)
		}
		answer := got.Content[0].(*sdk.TextContent).Text
		if query == "wheel" && !strings.Contains(answer, "Wheel second") || strings.Contains(answer, "Wheel first") || strings.Contains(answer, "Glaze the bowl") || strings.Contains(answer, "Omar's wheel") {
			t.Fatal(answer)
		}
	}
	got, err := dana.CallTool(t.Context(), &sdk.CallToolParams{Name: "team_forget", Arguments: map[string]any{"id": "a"}})
	if err != nil || got.IsError {
		t.Fatalf("forget owner: %v %v", got, err)
	}
}

func TestSentNotesUseSharedFeed(t *testing.T) {
	folder := os.Getenv("MODEL_DIR")
	if testing.Short() {
		t.Skip("needs MODEL_DIR")
	}
	model, err := embedding.Open(folder)
	if err != nil {
		t.Fatal(err)
	}
	h := newHubWith(t, model)
	dana, omar, ivy := h.connect(t, "token-dana"), h.connect(t, "token-omar"), h.connect(t, "token-ivy")
	for _, tt := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"id": "a", "project": "pottery", "title": "Two animals", "narrative": "A quokka met another quokka.", "files": []string{"studio/kiln.go"}}, "Shared with Company"},
		{map[string]any{"project": "pottery", "title": "Secret kiln", "type": "sensitive"}, "Nobody"},
		{map[string]any{"project": "garden", "title": "Secret garden"}, "Nobody"},
	} {
		got, callErr := dana.CallTool(t.Context(), &sdk.CallToolParams{Name: "team_save", Arguments: tt.args})
		if callErr != nil || got.IsError || !strings.Contains(got.Content[0].(*sdk.TextContent).Text, tt.want) {
			t.Fatalf("save: %v %v", got, callErr)
		}
	}
	if _, err = h.store.FillVectors(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		session     *sdk.ClientSession
		query, want string
	}{
		{omar, "quokka", "Two animals"}, {omar, "file:kiln.go type:note since:1d", "Two animals"}, {omar, "note:2", "Two animals"},
		{omar, "Secret", "Nothing found."}, {ivy, "file:kiln.go", "Nothing found."},
	} {
		got, callErr := tt.session.CallTool(t.Context(), &sdk.CallToolParams{Name: "team_search", Arguments: map[string]any{"query": tt.query}})
		if callErr != nil || got.IsError || !strings.Contains(got.Content[0].(*sdk.TextContent).Text, tt.want) {
			t.Fatalf("search %s: %v %v", tt.query, got, callErr)
		}
	}
	t.Run("meaning", func(t *testing.T) {
		if _, vectorErr := h.db.Exec(t.Context(), `UPDATE observation SET search = NULL`); vectorErr != nil {
			t.Fatal(vectorErr)
		}
		for _, session := range []*sdk.ClientSession{omar, ivy} {
			got, callErr := session.CallTool(t.Context(), &sdk.CallToolParams{Name: "team_search", Arguments: map[string]any{"query": "two pets that ran into each other"}})
			if callErr != nil || got.IsError || strings.Contains(got.Content[0].(*sdk.TextContent).Text, "Two animals") != (session == omar) {
				t.Fatalf("meaning: %v %v", got, callErr)
			}
		}
	})
	if err = h.store.Leave(t.Context(), "dana", h.teamID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = h.db.QueryRow(t.Context(), `SELECT count(*) FROM observation WHERE user_id = 'dana'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("remaining notes: %d %v", count, err)
	}
}

func TestSentArguments(t *testing.T) {
	h := newHub(t)
	dana := h.connect(t, "token-dana")
	for _, args := range []map[string]any{
		{"project": "pottery"}, {"title": "Bowl"}, {"project": "*", "title": "Bowl"}, {"project": " /branch", "title": "Bowl"},
		{"project": "pottery", "title": "Bowl", "written_at": "bad time"}, {"project": "pottery", "title": "Bowl", "id": 123},
		{"project": "pottery", "title": "Bowl", "user_id": "omar"}, {"project": "pottery", "title": "Bowl", "files": "bad files"},
		{"project": "pottery", "title": "Bowl", "id": strings.Repeat("x", 201)},
		{"project": strings.Repeat("x", 201), "title": "Bowl"},
		{"project": "pot\x00tery", "title": "Bowl"}, {"project": "pottery", "title": "Bowl", "id": "a\nShared with Garden"},
		{"project": "pottery", "title": "Bowl", "type": strings.Repeat("x", 101)},
	} {
		result, err := dana.CallTool(t.Context(), &sdk.CallToolParams{Name: "team_save", Arguments: args})
		if err != nil || !result.IsError {
			t.Errorf("invalid note: %v %v", result, err)
		}
	}
	result, err := dana.CallTool(t.Context(), &sdk.CallToolParams{Name: "team_save", Arguments: map[string]any{"project": "pottery", "title": "Bo\x00wl"}})
	if err != nil || result.IsError {
		t.Fatalf("generated id: %v %v", result, err)
	}
	first, _, _ := strings.Cut(result.Content[0].(*sdk.TextContent).Text, "\n")
	id, ok := strings.CutPrefix(first, "id: ")
	if !ok || id == "" {
		t.Fatal("missing generated id")
	}
	result, err = dana.CallTool(t.Context(), &sdk.CallToolParams{Name: "team_forget", Arguments: map[string]any{"id": id}})
	if err != nil || result.IsError {
		t.Fatalf("forget generated: %v %v", result, err)
	}
}
