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
	store, err := postgres.Open(ctx, dbURL.String(), nil)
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
	if _, err = store.Apply(ctx, memory.Page{MemberID: "dana", Epoch: "1", Through: 1, Changes: []memory.Change{{Seq: 1, SaveNote: &memory.Draft{DocID: "a", Project: "pottery", Type: "decision", Title: "Glaze the bowl", Words: "Glaze the bowl", WrittenAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}}}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(delivery.New(store, zap.NewNop()))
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
	if len(tools.Tools) != 1 || tools.Tools[0].Name != "team_search" || !tools.Tools[0].Annotations.ReadOnlyHint ||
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
