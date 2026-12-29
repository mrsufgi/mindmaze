package claudemem_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/mrsufgi/mindmaze/internal/delivery/claudemem"
	"github.com/mrsufgi/mindmaze/internal/domain/memory"
	"github.com/mrsufgi/mindmaze/internal/gateway/embedding"
	"github.com/mrsufgi/mindmaze/internal/gateway/postgres"
)

const secret = "projector secret of the test"

// hub is a server with an empty database of its own.
type hub struct {
	*testing.T
	url    string
	store  *postgres.Store
	db     *pgx.Conn
	logs   *bytes.Buffer
	teamID string
}

func newHub(t *testing.T) *hub {
	t.Helper()
	return newHubWith(t, nil)
}

func newHubWith(t *testing.T, model postgres.Model) *hub {
	t.Helper()
	return newHubAt(t, model, loginHeader)
}

// newHubAt is a hub behind a proxy that names who is signed in to it in the given header.
func newHubAt(t *testing.T, model postgres.Model, login string) *hub {
	t.Helper()
	server := os.Getenv("TEST_DATABASE_URL")
	if server == "" {
		if testing.Short() {
			t.Skip("needs TEST_DATABASE_URL")
		}
		t.Fatal("set TEST_DATABASE_URL to a Postgres server where this test may create databases, or run with -short")
	}
	ctx := t.Context()
	admin, err := pgx.Connect(ctx, server)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("mindmaze_test_%d", time.Now().UnixNano())
	if _, err = admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	address, err := url.Parse(server)
	if err != nil {
		t.Fatal(err)
	}
	address.Path = "/" + name
	store, err := postgres.Open(ctx, address.String(), model)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// The test's own context has ended by now.
		_, _ = admin.Exec(context.WithoutCancel(ctx), "DROP DATABASE "+name+" WITH (FORCE)")
		_ = admin.Close(context.WithoutCancel(ctx))
	})
	team, err := store.Migrate(ctx, "Test team")
	if err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	log := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(logs), zap.DebugLevel))
	listener := httptest.NewServer(claudemem.New(store, team, "http://hub.test", secret, login, log).Handler())
	t.Cleanup(listener.Close)
	db, err := pgx.Connect(ctx, address.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(context.WithoutCancel(ctx)) })
	h := &hub{T: t, url: listener.URL, store: store, db: db, logs: logs, teamID: team.ID}
	for _, member := range []memory.Member{{ID: "dana", Name: "Dana", Role: "owner"}, {ID: "omar", Name: "Omar", Role: "member"}} {
		if err = store.Invite(ctx, member, "invite of "+member.ID); err != nil {
			t.Fatal(err)
		}
		if _, err = store.Join(ctx, "invite of "+member.ID, "token of "+member.ID); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

// call sends body as JSON when there is one, and returns the status and the answer.
func (h *hub) call(method, path, member string, body any) (status int, answer string) {
	h.Helper()
	header := http.Header{"Authorization": {"Bearer token of " + member}, "X-User-Id": {member}}
	return h.send(method, path, header, body)
}

func (h *hub) send(method, path string, header http.Header, body any) (status int, answer string) {
	h.Helper()
	status, answer, _ = h.sendWithHeaders(method, path, header, body)
	return status, answer
}

func (h *hub) sendWithHeaders(method, path string, header http.Header, body any) (status int, answer string, headers http.Header) {
	h.Helper()
	var sent []byte
	if body != nil {
		var err error
		if sent, err = json.Marshal(body); err != nil {
			h.Fatal(err)
		}
	}
	return h.sendRaw(method, path, header, sent)
}

func (h *hub) sendBytes(method, path string, header http.Header, sent []byte) (status int, answer string) {
	h.Helper()
	status, answer, _ = h.sendRaw(method, path, header, sent)
	return status, answer
}

func (h *hub) sendRaw(method, path string, header http.Header, sent []byte) (status int, answer string, headers http.Header) {
	h.Helper()
	request, err := http.NewRequestWithContext(h.Context(), method, h.url+path, bytes.NewReader(sent))
	if err != nil {
		h.Fatal(err)
	}
	request.Header = header
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		h.Fatal(err)
	}
	defer response.Body.Close()
	received, err := io.ReadAll(response.Body)
	if err != nil {
		h.Fatal(err)
	}
	return response.StatusCode, string(received), response.Header
}

// must is call for a request that has to work.
func (h *hub) must(method, path, member string, body any) string {
	h.Helper()
	status, answer := h.call(method, path, member, body)
	if status != http.StatusOK {
		h.Fatalf("%s %s: %d %s", method, path, status, answer)
	}
	return answer
}

func (h *hub) share(member string, projects any) {
	h.Helper()
	h.must(http.MethodPost, "/api/teambrain/cli/membership", member, map[string]any{"broadcasting": true, "projects": projects})
}

type op struct {
	Seq  int64  `json:"seq,string"`
	Body string `json:"body"`
}

// push sends operations as the sync service does.
func (h *hub) push(member, epoch string, after int64, bodies ...string) (status int, answer string) {
	h.Helper()
	ops := make([]op, 0, len(bodies))
	written := fmt.Sprintf(`"created_at_epoch":"%d"`, time.Now().UnixMilli()+1)
	for i, body := range bodies {
		ops = append(ops, op{Seq: after + int64(i) + 1, Body: strings.Replace(body, now, written, 1)})
	}
	return h.send(http.MethodPost, "/internal/project", http.Header{"Authorization": {"Bearer " + secret}}, map[string]any{
		"user_id": member, "epoch": epoch, "ops": ops,
		"from_seq_exclusive": strconv.FormatInt(after, 10), "through_seq": strconv.FormatInt(after+int64(len(ops)), 10),
	})
}

const now = `"created_at_epoch":"0"` // Replaced with the time of the push.

func note(id, title, more string) string {
	return fmt.Sprintf(`{"kind":"observation","id":%q,"payload":{%s,"project":"webapp","title":%q%s}}`, id, now, title, more)
}

func entry(id, fields string) string {
	return fmt.Sprintf(`{"kind":"work_state","id":%q,"payload":{%s,"project":"webapp","list_name":"launch","fields":%s}}`, id, now, fields)
}

func (h *hub) titles() []string {
	h.Helper()
	return h.find("")
}

// find lists the titles of the notes that a filter lets through.
func (h *hub) find(filter string) []string {
	h.Helper()
	var page struct {
		Memories []struct {
			Title string `json:"title"`
		} `json:"memories"`
	}
	if err := json.Unmarshal([]byte(h.must(http.MethodGet, "/api/teambrain/cli/memories?"+filter, "omar", nil)), &page); err != nil {
		h.Fatal(err)
	}
	titles := make([]string, 0, len(page.Memories))
	for _, shared := range page.Memories {
		titles = append(titles, shared.Title)
	}
	return titles
}

// untilItWaits returns once a change waits for a lock of tx, or is done without waiting.
func (h *hub) untilItWaits(tx pgx.Tx, changed <-chan error) {
	h.Helper()
	for waits := false; !waits && len(changed) == 0; {
		if err := tx.QueryRow(h.Context(), `SELECT EXISTS (
			SELECT FROM pg_locks WHERE NOT granted AND pg_backend_pid() = ANY (pg_blocking_pids(pid)))`).Scan(&waits); err != nil {
			h.Fatal(err)
		}
	}
}

func equal[T any](t *testing.T, what string, want, got T) {
	t.Helper()
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("%s (-want +got):\n%s", what, diff)
	}
}

func TestAnEmptyMemoryAnswersWithListsAndNotNull(t *testing.T) {
	h := newHub(t)
	team := `{"id":"` + h.teamID + `","name":"Test team"`
	for path, want := range map[string]string{
		"/healthz":                              `{"ok":true}`,
		"/api/teambrain/cli/board":              `{"findings":[],"lists":[]}`,
		"/api/teambrain/cli/memories":           `{"memories":[],"next":null,"scopes":[]}`,
		"/api/teambrain/brief?project=WebApp/x": `{"projectKey":"webapp","team":` + team + `},"text":""}`,
		"/api/teambrain/cli/status": `{"teams":[` + team +
			`,"broadcasting":false,"projects":[],"role":"owner","seat_limit":1000,"seats_used":2}]}`,
	} {
		equal(t, path, canonical(t, want), canonical(t, h.must(http.MethodGet, path, "dana", nil)))
	}
	equal(t, "search", `{"results":[],"text":""}`,
		canonical(t, h.must(http.MethodPost, "/api/teambrain/search", "dana", map[string]any{"query": "anything"})))
	h.must(http.MethodPost, "/api/teambrain/cli/leave", "omar", map[string]any{})
	equal(t, "after leaving", `{"teams":[]}`, h.must(http.MethodGet, "/api/teambrain/cli/status", "omar", nil))
}

func TestWhoeverLeftReadsAndSyncsNothing(t *testing.T) {
	h := newHub(t)
	if err := h.store.Invite(t.Context(), memory.Member{ID: "omar", Name: "Omar", Role: "member"}, "second invite"); err != nil {
		t.Fatal(err)
	}
	h.must(http.MethodPost, "/api/teambrain/cli/leave", "omar", map[string]any{})
	for path, want := range map[string]int{
		"/api/teambrain/cli/memories": http.StatusNotFound,
		"/api/teambrain/cli/board":    http.StatusNotFound,
		"/internal/verify":            http.StatusUnauthorized,
	} {
		if status, answer := h.call(http.MethodGet, path, "omar", nil); status != want {
			t.Errorf("%s: %d %s, want %d", path, status, answer, want)
		}
	}
	if _, err := h.store.Join(t.Context(), "second invite", "token"); !errors.Is(err, memory.ErrInvite) {
		t.Errorf("an invite from before leaving still works: %v", err)
	}
}

// A sync holds the member's lock and then needs the member's row. Were revoke to take the row first, each would wait
// for the other.
func TestRevokeWaitsForASyncWithoutBlockingIt(t *testing.T) {
	h, ctx := newHub(t), t.Context()
	page, err := h.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = page.Exec(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
		t.Fatal(err)
	}
	if _, err = page.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('dana'))`); err != nil {
		t.Fatal(err)
	}
	revoked := make(chan error, 1)
	go func() { revoked <- h.store.Revoke(ctx, "dana") }()
	h.untilItWaits(page, revoked)
	if _, err = page.Exec(ctx, `SELECT FROM member WHERE user_id = 'dana' FOR KEY SHARE`); err != nil {
		t.Errorf("revoke holds the row the sync needs: %v", err)
	}
	if err = page.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-revoked; err != nil {
		t.Error(err)
	}
	if status, _ := h.call(http.MethodGet, "/internal/verify", "dana", nil); status != http.StatusUnauthorized {
		t.Errorf("a revoked token: %d", status)
	}
}

func canonical(t *testing.T, text string) string {
	t.Helper()
	value := jsontext.Value(text)
	if err := value.Canonicalize(); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	return string(value)
}

func TestCallersWithoutTheRightTokenAreRefused(t *testing.T) {
	h := newHub(t)
	page := map[string]any{"user_id": "dana", "epoch": "1", "from_seq_exclusive": "0", "through_seq": "0", "ops": []op{}}
	for _, tt := range []struct {
		method, path string
		header       http.Header
		want         int
	}{
		{http.MethodPost, "/internal/project", http.Header{"Authorization": {"Bearer wrong"}}, http.StatusUnauthorized},
		{http.MethodPost, "/internal/project", http.Header{}, http.StatusUnauthorized},
		{http.MethodGet, "/internal/verify", http.Header{"Authorization": {"Bearer token of dana"}, "X-User-Id": {"omar"}}, http.StatusUnauthorized},
		{http.MethodGet, "/internal/verify", http.Header{"Authorization": {"Bearer token of dana"}}, http.StatusUnauthorized},
		{http.MethodGet, "/api/teambrain/cli/board", http.Header{}, http.StatusUnauthorized},
		{http.MethodGet, "/api/teambrain/cli/board", http.Header{"Authorization": {"Bearer x"}, "X-User-Id": {"\xff"}}, http.StatusUnauthorized},
		{http.MethodGet, "/api/teambrain/cli/board?team_id=other", http.Header{"Authorization": {"Bearer token of dana"}, "X-User-Id": {"dana"}}, http.StatusNotFound},
	} {
		if status, answer := h.send(tt.method, tt.path, tt.header, page); status != tt.want {
			t.Errorf("%s %s: %d %s, want %d", tt.method, tt.path, status, answer, tt.want)
		}
	}
	if status, _ := h.call(http.MethodPost, "/api/teambrain/cli/leave", "dana", map[string]any{"team_id": "other"}); status != http.StatusNotFound {
		t.Errorf("leaving another team: %d", status)
	}
}

func TestNobodySharesEverythingByMistake(t *testing.T) {
	h := newHub(t)
	for _, body := range []map[string]any{
		{"broadcasting": true},
		{"broadcasting": true, "projects": "webapp"},
		{"broadcasting": true, "projects": []string{"*"}},
		{"broadcasting": true, "projects": []string{"/srv/app"}},
		{"projects": nil},
	} {
		if status, answer := h.call(http.MethodPost, "/api/teambrain/cli/membership", "dana", body); status != http.StatusBadRequest {
			t.Errorf("%v: %d %s", body, status, answer)
		}
	}
	if status := h.must(http.MethodGet, "/api/teambrain/cli/status", "dana", nil); !strings.Contains(status, `"broadcasting":false`) {
		t.Errorf("a refused choice was kept: %s", status)
	}
	if status, _ := h.call(http.MethodPost, "/api/teambrain/cli/backfill", "dana", map[string]any{"days": 7}); status != http.StatusConflict {
		t.Errorf("backfill without sharing: %d", status)
	}
	h.share("dana", []string{"webapp"})
	if err := h.store.SetShares(t.Context(), "dana", h.teamID, nil); err != nil {
		t.Fatal(err)
	}
	if status := h.must(http.MethodGet, "/api/teambrain/cli/status", "dana", nil); !strings.Contains(status, `"projects":[]`) {
		t.Errorf("no list of projects left some shared: %s", status)
	}
}

func TestPagesAreSavedOnceInOrder(t *testing.T) {
	h := newHub(t)
	h.share("dana", []string{"webapp"})
	if status, answer := h.push("dana", "1", 0, note("a", "one", ""), note("b", "two", "")); status != http.StatusOK {
		t.Fatalf("%d %s", status, answer)
	} else {
		equal(t, "receipt", `{"epoch":"1","projected_through_seq":"2","protocol_version":1}`, answer)
	}
	if status, answer := h.push("dana", "1", 5, note("z", "from the future", "")); status != http.StatusConflict || !strings.Contains(answer, "checkpoint_gap") {
		t.Errorf("a gap: %d %s", status, answer)
	}
	// The same page again, now with other content, and one new change behind it.
	h.push("dana", "1", 0, note("a", "changed", ""), note("b", "changed", ""), note("c", "three", ""))
	equal(t, "after a page that was sent twice", []string{"three", "two", "one"}, h.titles())
	h.push("dana", "1", 3, note("a", "one, edited", ""), `{"kind":"observation","id":"b","deleted":true,"payload":null}`)
	equal(t, "after an edit and a delete", []string{"three", "one, edited"}, h.titles())
	h.push("dana", "2", 0, note("d", "a new log", ""))
	equal(t, "after a new epoch", []string{"a new log"}, h.titles())
}

func TestAMoveTakesTheNotesItNames(t *testing.T) {
	h := newHub(t)
	h.share("dana", []string{"webapp"})
	h.push("dana", "1", 0, note("a", "moves", `,"memory_session_id":"s1"`), note("b", "stays", `,"memory_session_id":"s2"`))
	h.push("dana", "1", 2, `{"kind":"mutation","id":"m1","mutation":{"op":"remap_project","where":{},"fields":{"project":"home"}}}`,
		`{"kind":"mutation","id":"m2","mutation":{"op":"remap_project","where":{"memory_session_id":"s1"},"fields":{"project":"home"}}}`)
	equal(t, "titles", []string{"stays"}, h.titles())
	h.push("dana", "1", 4, `{"kind":"mutation","id":"m3","mutation":{"op":"remap_project","where":{"project":"webapp"},"fields":{"merged_into_project":"home"}}}`)
	equal(t, "titles after a merge that names no new project", []string{"stays"}, h.find("project=webapp"))
	// A path has no project key, and must not keep the one of the project it left.
	h.push("dana", "1", 5, `{"kind":"mutation","id":"m4","mutation":{"op":"remap_project","where":{"memory_session_id":"s2"},"fields":{"project":"/private"}}}`)
	equal(t, "titles after a move to a path", []string{}, h.titles())
	h.push("dana", "1", 6, `{"kind":"mutation","id":"m5","mutation":{"op":"remap_project","where":{"memory_session_id":"s1"},"fields":{"project":"webapp"}}}`)
	equal(t, "back in a shared project", []string{"moves"}, h.titles())
}

// A slow page is sent again and again. If the end of the caller's patience undid it, it would never be saved.
func TestAChangeIsSavedAfterTheCallerGaveUp(t *testing.T) {
	for name, change := range map[string]struct {
		run  func(context.Context, *postgres.Store, string) error
		want []string
	}{
		"a page": {func(ctx context.Context, store *postgres.Store, _ string) error {
			_, err := store.Apply(ctx, memory.Page{MemberID: "dana", Epoch: "1", After: 1, Through: 2, Changes: []memory.Change{{
				Seq: 2, SaveNote: &memory.Draft{DocID: "b", Project: "webapp", Type: "bugfix", Title: "slow", WrittenAt: time.Now()},
			}}})
			return err
		}, []string{"slow", "early"}},
		"no more sharing": {func(ctx context.Context, store *postgres.Store, teamID string) error {
			return store.SetShares(ctx, "dana", teamID, nil)
		}, []string{}},
		"leaving": {func(ctx context.Context, store *postgres.Store, teamID string) error {
			return store.Leave(ctx, "dana", teamID)
		}, []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			h, ctx := newHub(t), t.Context()
			h.share("dana", []string{"webapp"})
			h.push("dana", "1", 0, note("a", "early", ""))
			other, err := h.db.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = other.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('dana'))`); err != nil {
				t.Fatal(err)
			}
			impatient, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			changed := make(chan error, 1)
			go func() { changed <- change.run(impatient, h.store, h.teamID) }()
			<-impatient.Done()
			if err = other.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err = <-changed; err != nil {
				t.Error(err)
			}
			equal(t, "titles", change.want, h.titles())
		})
	}
}

func TestTextThatPostgresCannotHoldIsCleanedOrSkipped(t *testing.T) {
	h := newHub(t)
	h.share("dana", []string{"webapp"})
	random := make([]byte, 8000)
	_, _ = rand.Read(random)
	tooLongForAnIndex := hex.EncodeToString(random)
	status, answer := h.push("dana", "1", 0,
		`{"kind":"observation","id":"half","payload":{`+now+`,"project":"webapp","title":"half \ud83d and \u0000 and \\u0000 <b>&"}}`,
		`{"kind":"observation","id":"null","payload":{`+now+`,"project":null,"title":"QUOTED"}}`,
		`{"kind":"observation","id":"undated","payload":{"created_at_epoch":"9223372036854775807","project":"webapp","title":"QUOTED"}}`,
		`{"kind":"observation","id":"QUOTED`,
		note("QUOTED"+tooLongForAnIndex, "QUOTED", ""),
		note("plain", "plain", `,"facts":null`),
	)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, answer)
	}
	equal(t, "titles", []string{"plain", `half � and  and \u0000 <b>&`}, h.titles())
	if got := strings.Count(h.logs.String(), "op_skipped"); got != 4 {
		t.Errorf("%d changes were reported as skipped, want 4:\n%s", got, h.logs)
	}
	if strings.Contains(h.logs.String(), "QUOTED") {
		t.Errorf("the log quotes a note:\n%s", h.logs)
	}
}

func TestWorkListsKeepTheOrderAndTypesOfTheirFields(t *testing.T) {
	h := newHub(t)
	h.share("dana", nil)
	private := make([]string, 0, 8)
	for i, name := range []string{"my-focus", "my-rules", "agent-lifecycle", "owner-goals", "owner-goals/2026", "top-of-mind:x", "__my_work_v12:x"} {
		private = append(private, strings.Replace(entry("p"+strconv.Itoa(i), `{"task":"PRIVATE"}`), "launch", name, 1))
	}
	h.push("dana", "0", 0, private...)
	if board := h.must(http.MethodGet, "/api/teambrain/cli/board", "omar", nil); strings.Contains(board, "PRIVATE") {
		t.Errorf("the board shows claude-mem's own lists: %s", board)
	}
	h.push("dana", "1", 0,
		entry("1", `{"zone":"eu","b":2,"a\u0000":"x\u0000y"}`),
		entry("2", `{"task":"ship","status":"doing","owner":"Dana","blocked":false}`),
		entry("3", `{"task":"plan","status":"dropped"}`))
	var board struct {
		Lists []struct {
			State jsontext.Value `json:"state"`
			Tasks jsontext.Value `json:"tasks"`
			Done  int            `json:"closed_task_count"`
		} `json:"lists"`
	}
	if err := json.Unmarshal([]byte(h.must(http.MethodGet, "/api/teambrain/cli/board", "omar", nil)), &board); err != nil {
		t.Fatal(err)
	}
	if len(board.Lists) != 1 || board.Lists[0].Done != 1 {
		t.Fatalf("board: %+v", board)
	}
	// jsonb orders the fields of one write by length, then by letter.
	equal(t, "state", `[["a","xy"],["b",2],["zone","eu"]]`, string(board.Lists[0].State))
	if tasks := string(board.Lists[0].Tasks); !strings.Contains(tasks, `[["owner","Dana"],["blocked",false]]`) {
		t.Errorf("tasks: %s", tasks)
	}
}

func TestAPageOfFourMegabytesIsSaved(t *testing.T) {
	h := newHub(t)
	h.share("dana", nil)
	bodies := make([]string, 0, 16)
	for i := range 16 {
		bodies = append(bodies, note(strconv.Itoa(i), fmt.Sprint("note ", i), `,"narrative":"`+strings.Repeat("a long text ", 20_000)+`"`))
	}
	if status, answer := h.push("dana", "1", 0, bodies...); status != http.StatusOK {
		t.Fatalf("%d %s", status, answer)
	}
	if got := len(h.titles()); got != 16 {
		t.Errorf("%d notes, want 16", got)
	}
}

func TestMemoriesCanBeFiltered(t *testing.T) {
	h := newHub(t)
	h.share("dana", nil)
	h.share("omar", nil)
	h.push("dana", "1", 0, note("a", "red kite", ""), note("b", "blue kite", ""), strings.Replace(note("c", "red ball", ""), "webapp", "other", 1))
	h.push("omar", "1", 0, note("a", "red kite of omar", ""))
	for filter, want := range map[string][]string{
		"author=omar":                           {"red kite of omar"},
		"project=other/branch":                  {"red ball"},
		"query=kites":                           {"red kite of omar", "blue kite", "red kite"},
		"author=dana&project=webapp&query=blue": {"blue kite"},
		"query=nothing":                         {},
		"project=/a/path":                       {},
	} {
		equal(t, filter, want, h.find(filter))
	}
}

func TestNotesAreFoundByTheirFiles(t *testing.T) {
	h := newHub(t)
	h.share("dana", nil)
	random := make([]byte, 8000)
	_, _ = rand.Read(random)
	h.push("dana", "1", 0,
		note("a", "On Linux", `,"files_read":["/srv/x/internal/gateway/postgres/share.go"],"files_modified":[]`),
		note("b", "On Windows", `,"files_read":null,"files_modified":["C:\\x\\Postgres\\Share.go","src/kiln.go"]`),
		note("c", "Changed only", `,"files_modified":["odd.go"]`),
		note("d", "Long", `,"files_read":["`+hex.EncodeToString(random)+`","src/long.go"]`),
		note("e", "Without files", ""))
	for question, want := range map[string][]string{
		"file:share.go":          {"On Windows", "On Linux"},
		"file:Postgres/share.GO": {"On Windows", "On Linux"},
		"file:/srv/x/internal/gateway/postgres/share.go": {"On Linux"},
		"file:are.go":                  {},
		"file:gres/share.go":           {},
		"file:kiln.go file:odd.go":     {"Changed only", "On Windows"},
		"file:src/kiln.go file:odd.go": {"Changed only", "On Windows"},
		"file:long.go":                 {"Long"},
	} {
		equal(t, question, want, h.ask(question))
	}
	h.push("dana", "1", 5, note("a", "On Linux", `,"files_read":["src/moved.go"]`))
	equal(t, "the old file after an edit", []string{"On Windows"}, h.ask("file:share.go"))
	equal(t, "the new file after an edit", []string{"On Linux"}, h.ask("file:moved.go"))
	equal(t, "log", "", h.logs.String())
}

func TestFiltersNarrowEveryKindOfQuestion(t *testing.T) {
	h := newHubWith(t, pottery)
	h.share("dana", []string{"webapp"})
	h.share("omar", nil)
	if _, err := h.db.Exec(t.Context(), `UPDATE share SET since = '-infinity'`); err != nil {
		t.Fatal(err)
	}
	// As many as an answer has places, and newer than the decision teammates can read.
	for i := range int64(5) {
		h.push("dana", "1", i, strings.Replace(
			note(fmt.Sprint("p", i), "Dana's private kiln", `,"type":"decision","files_read":["src/glaze.go"]`), "webapp", "home", 1))
	}
	h.push("dana", "1", 5,
		strings.Replace(note("a", "Dana's old kiln decision", `,"type":"decision","files_read":["src/glaze.go"]`), now, fmt.Sprintf(`"created_at_epoch":"%d"`, time.Now().Add(-2*time.Hour).UnixMilli()), 1),
		note("b", "Dana's kiln change", `,"type":"change"`))
	h.push("omar", "1", 0, note("a", "Omar's kiln decision", `,"type":"Decision","facts":["Cobalt"],"files_read":["src/glaze.go"]`))
	h.fill()
	for filters, want := range map[string][]string{
		"type:decision":                    {"Dana's old kiln decision", "Omar's kiln decision"},
		"type:decision type:change":        {"Dana's kiln change", "Dana's old kiln decision", "Omar's kiln decision"},
		"type:unknown":                     {},
		"since:1h":                         {"Dana's kiln change", "Omar's kiln decision"},
		"since:1d":                         {"Dana's kiln change", "Dana's old kiln decision", "Omar's kiln decision"},
		"file:glaze.go":                    {"Dana's old kiln decision", "Omar's kiln decision"},
		"file:src/glaze.go since:1h":       {"Omar's kiln decision"},
		"type:decision since:1h":           {"Omar's kiln decision"},
		"type:decision Dana":               {"Dana's old kiln decision"},
		"type:change since:1h Omar":        {},
		"file:glaze.go type:decision Dana": {"Dana's old kiln decision"},
		"file:glaze.go type:change":        {},
	} {
		// Without a topic, by words and only by meaning.
		for _, topic := range []string{"", " kiln", " furnace"} {
			got := h.ask(filters + topic)
			slices.Sort(got)
			equal(t, filters+topic, want, got)
		}
	}
	equal(t, "a question without words", []string{}, h.ask("?!"))
	equal(t, "a word that only a fact has", []string{"Omar's kiln decision"}, h.ask("cobalt"))
	for question, want := range map[string]string{
		"type:change":        `^Filters: type:change\.\n\nDana:\n(?s:.*)\n\nNo close match: Omar\.\n\n`,
		"type:change kiln":   `^Filters: type:change\.\n\nDana:\n(?s:.*)\n\nNo close match: Omar\.\n\n`,
		"type:change Omar":   `^Nothing found\. Filters: type:change, by Omar\.$`,
		"type:change cobalt": `^Nothing found\. Filters: type:change\.$`,
	} {
		if text := h.answer(question).Text; !regexp.MustCompile(want).MatchString(text) {
			t.Errorf("%s answers\n%s\nand not %s", question, text, want)
		}
	}
	h.push("dana", "1", 7, note("c", "1", ""), note("d", "2", ""), note("e", "3", ""), note("f", "4", ""), note("g", "5", ""))
	if titles := h.ask("since:1h"); len(titles) != 5 || !slices.Contains(titles, "Omar's kiln decision") {
		t.Errorf("the later notes of Dana leave no room for Omar: %q", titles)
	}
}

// A search looks at a limited number of notes, and the ones a filter drops must not use them up.
func TestAFilterFindsOneNoteAmongMany(t *testing.T) {
	bodies := make([]string, 0, 1101)
	bodies = append(bodies, note("a", "A kiln and a glaze", `,"type":"decision"`))
	for i := range 1100 {
		bodies = append(bodies, note(strconv.Itoa(i), fmt.Sprint("Kiln ", i), ""))
	}
	for name, question := range map[string]string{"by words": "type:decision kiln", "by meaning": "type:decision furnace"} {
		t.Run(name, func(t *testing.T) {
			h := newHubWith(t, pottery)
			h.share("dana", nil)
			h.push("dana", "1", 0, bodies...)
			if name == "by meaning" {
				h.fill()
			}
			equal(t, question, []string{"A kiln and a glaze"}, h.ask(question))
		})
	}
}

// In a large memory only the rarest words pick the notes. One that no filtered note holds would pick nothing, and a
// hidden note does not count as one.
func TestAFilterPassesOverWordsItsNotesLack(t *testing.T) {
	// The search reads the notes that hold a word or the ones the filter leaves, whichever are fewer.
	for name, tt := range map[string]struct{ decisions, notes int }{
		"few decisions": {1, 1e9}, "many decisions": {600, 110_000},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHub(t)
			h.share("dana", []string{"webapp"})
			bodies := make([]string, 0, 3+tt.decisions)
			bodies = append(bodies, note("b", "Kiln two", ""), note("c", "Amber", ""),
				strings.Replace(note("p", "Private amber", `,"type":"decision"`), "webapp", "home", 1))
			for i := range tt.decisions {
				bodies = append(bodies, note(strconv.Itoa(i), "Kiln one", `,"type":"decision"`))
			}
			h.push("dana", "1", 0, bodies...)
			if _, err := h.db.Exec(t.Context(), `ANALYZE observation`); err != nil {
				t.Fatal(err)
			}
			if _, err := h.db.Exec(t.Context(), `UPDATE pg_class SET reltuples = $1 WHERE oid = 'observation'::regclass`, tt.notes); err != nil {
				t.Fatal(err)
			}
			equal(t, "without a filter", []string{"Amber"}, h.ask("amber kiln"))
			equal(t, "with a filter", []string{"Kiln one"}, slices.Compact(h.ask("type:decision amber kiln")))
		})
	}
}

// Kiln is in nearly every decision and tells little about one, however rare it is in all the notes.
func TestAWordIsAsRareAsAmongTheFilteredNotes(t *testing.T) {
	h := newHub(t)
	h.share("dana", nil)
	bodies := make([]string, 0, 11)
	bodies = append(bodies,
		note("a", "The glaze", `,"type":"decision","narrative":"One amber vase"`),
		note("b", "The heat", `,"type":"decision","narrative":"`+strings.Repeat("kiln ", 20)+`"`))
	for i := range 9 {
		bodies = append(bodies, note(strconv.Itoa(i), "Another", `,"type":"decision","narrative":"One kiln"`))
	}
	h.push("dana", "1", 0, bodies...)
	if _, err := h.db.Exec(t.Context(), `UPDATE pg_class SET reltuples = 1e6 WHERE oid = 'observation'::regclass`); err != nil {
		t.Fatal(err)
	}
	equal(t, "best decision", []string{"The glaze"}, h.ask("type:decision amber kiln")[:1])
}

func TestAQuestionCanOpenANote(t *testing.T) {
	h := newHub(t)
	h.share("dana", []string{"webapp"})
	h.share("omar", nil)
	if _, err := h.db.Exec(t.Context(), `UPDATE share SET since = '-infinity'`); err != nil {
		t.Fatal(err)
	}
	session := `,"memory_session_id":"s1"`
	h.push("omar", "1", 0, note("a", "Of Omar", session))
	h.push("dana", "1", 0,
		strings.Replace(note("a", "Day of the kiln", session+`,"subtitle":"Before the edit","facts":["Before the edit"]`), now, `"created_at_epoch":"1609459200000"`, 1),
		note("a", "Day of the kiln", session+`,"type":"decision","subtitle":"A subtitle","narrative":"The whole text.",`+
			`"facts":["One fact"],"files_read":["src/kiln.go"],"files_modified":["src/glaze.go","src/kiln.go"]`),
		strings.Replace(note("p", "PRIVATE", session), "webapp", "home", 1),
		note("x", "Of another session", `,"memory_session_id":"s2"`),
		note("y", "Of no session", `,"facts":["Alone"]`),
		note("z", "Of no session either", ""))
	around := make([]string, 0, 12)
	for i := range 6 {
		before := note(fmt.Sprint("before", i), fmt.Sprint("Before ", i), session)
		around = append(around,
			strings.Replace(before, now, fmt.Sprintf(`"created_at_epoch":"%d"`, 1609459100000+i), 1),
			strings.Replace(note(fmt.Sprint("after", i), fmt.Sprint("After ", i), session), now, fmt.Sprintf(`"created_at_epoch":"%d"`, 1609459200001+i), 1))
	}
	h.push("dana", "1", 6, around...)
	ids := map[string]string{}
	rows, _ := h.db.Query(t.Context(), `SELECT title, id::text FROM observation`)
	var title, id string
	if _, err := pgx.ForEachRow(rows, []any{&title, &id}, func() error { ids[title] = id; return nil }); err != nil {
		t.Fatal(err)
	}

	want := `Dana:
#0 2021-01-01 [decision] Day of the kiln · webapp
  A subtitle
  The whole text.
  - One fact
  file:src/glaze.go
  file:src/kiln.go

In the same session:
- #0 2020-12-31 [discovery] Before 1
- #0 2020-12-31 [discovery] Before 2
- #0 2020-12-31 [discovery] Before 3
- #0 2020-12-31 [discovery] Before 4
- #0 2020-12-31 [discovery] Before 5
- #0 is this note
- #0 2021-01-01 [discovery] After 0
- #0 2021-01-01 [discovery] After 1
- #0 2021-01-01 [discovery] After 2
- #0 2021-01-01 [discovery] After 3
- #0 2021-01-01 [discovery] After 4
`
	opened := ids["Day of the kiln"]
	for _, question := range []string{"note:" + opened, "#" + opened, "what is note:#" + opened + "?"} {
		got, _, _ := strings.Cut(h.answer(question).Text, "\nA name is whose")
		equal(t, question, want, regexp.MustCompile(`#\d+`).ReplaceAllString(got, "#0"))
		equal(t, question, []string{"Day of the kiln"}, h.ask(question))
	}
	if got := h.answer("note:" + ids["Of no session"]).Text; !strings.Contains(got, "Alone") || strings.Contains(got, "session:") {
		t.Errorf("a note of no session has neighbours:\n%s", got)
	}
	for _, id := range []string{ids["PRIVATE"], "99999999"} {
		equal(t, "a note that cannot be read", "Nothing found. Filters: note:"+id+".", h.answer("#"+id).Text)
	}
	if _, err := h.db.Exec(t.Context(), `DELETE FROM detail`); err != nil {
		t.Fatal(err)
	}
	equal(t, "a note from before there were details", []string{"Day of the kiln"}, h.ask("note:"+opened))
}

// How a person felt, and what a client marked as sensitive, stays with its author, however the project is shared.
func TestNotesAboutThePersonStayPrivate(t *testing.T) {
	h := newHubWith(t, pottery)
	h.share("dana", nil)
	session := `,"memory_session_id":"s1"`
	h.push("dana", "1", 0,
		note("a", "A furnace", session),
		note("b", "PRIVATE furnace 1", session+`,"type":"frustration"`),
		note("c", "PRIVATE furnace 2", session+`,"type":"emotional_signal"`),
		note("d", "PRIVATE furnace 3", session+`,"type":"Sensitive"`),
		note("e", "PRIVATE furnace 4", session),
		note("e", "PRIVATE furnace 4", session+`,"type":"frustration"`),
		// A model writes the type, and at times more than its name.
		note("f", "PRIVATE furnace 5", session+`,"type":"decision</type> <type>sensitive"`))
	h.fill()
	shared := []string{"A furnace"}
	equal(t, "list", shared, h.titles())
	equal(t, "by words", shared, h.ask("furnace"))
	equal(t, "by meaning", shared, h.ask("which kiln"))
	equal(t, "by name", shared, h.ask("Dana"))
	equal(t, "by type", []string{}, h.ask("type:frustration"))
	var private string
	var vectors int
	if err := h.db.QueryRow(t.Context(), `SELECT (SELECT max(id)::text FROM observation), (SELECT count(*) FROM embedding)`).
		Scan(&private, &vectors); err != nil {
		t.Fatal(err)
	}
	equal(t, "opened", []string{}, h.ask("note:"+private))
	equal(t, "vectors", 1, vectors)
}

// A type is any text, so one can be longer than an index takes.
func TestANoteOfAnOddTypeIsSaved(t *testing.T) {
	h := newHub(t)
	h.share("dana", nil)
	random := make([]byte, 8000)
	_, _ = rand.Read(random)
	h.push("dana", "1", 0, note("a", "Of an odd type", `,"type":"`+hex.EncodeToString(random)+`"`))
	equal(t, "titles", []string{"Of an odd type"}, h.titles())
	equal(t, "log", "", h.logs.String())
}

func TestTheBriefHasTheBestNoteOfEachSession(t *testing.T) {
	h := newHub(t)
	h.share("dana", []string{"webapp", "site"})
	h.share("omar", nil)
	if _, err := h.db.Exec(t.Context(), `UPDATE share SET since = '2020-01-01'`); err != nil {
		t.Fatal(err)
	}
	var bodies []string
	write := func(session, noteType, title string) {
		id := strconv.Itoa(len(bodies))
		at := `"created_at_epoch":"` + strconv.Itoa(1609459200000+1000*len(bodies)) + `"`
		bodies = append(bodies, strings.Replace(note(id, title, `,"type":"`+noteType+`","memory_session_id":"`+session+`"`), now, at, 1))
	}
	write("other", "decision", "An older decision")
	write("other", "correction", "Decided")
	write("other", "feature", "Built after it")
	write("other", "discovery", "Found after it")
	write("forgotten", "decision", "Of the seventh session")
	write("changes", "discovery", "Found")
	write("changes", "bugfix", "Fixed")
	write("changes", "refactor", "Tidied")
	write("changes", "discovery", "Found again")
	write("finds", "discovery", "First")
	write("finds", "discovery", "Second")
	write("finds", "security_note", "Of a type that is not shown")
	write("alone", "security_note", "Of a type that is not shown")
	write("feature", "feature", "A feature")
	write("change", "change", "A change")
	write("fix", "bugfix", "A fix")
	write("other", "discovery", "The latest of all")
	write("changes", "decision", "From before the project was shared")
	bodies[len(bodies)-1] = strings.Replace(bodies[len(bodies)-1], fmt.Sprintf(`"created_at_epoch":"%d"`, 1609459200000+1000*(len(bodies)-1)), `"created_at_epoch":"946684800000"`, 1)
	write("site", "decision", "Of another project")
	bodies[len(bodies)-1] = strings.Replace(bodies[len(bodies)-1], "webapp", "site", 1)
	h.push("dana", "1", 0, bodies...)
	h.push("omar", "1", 0, note("a", "Omar's own", `,"type":"decision"`))
	var brief found
	if err := json.Unmarshal([]byte(h.must(http.MethodGet, "/api/teambrain/brief?project=WebApp/branch", "omar", nil)), &brief); err != nil {
		t.Fatal(err)
	}
	line := regexp.MustCompile(`(?m)^- (\w+): #\d+ 2021-01-01 \[\w+\] (.*)$`)
	titles := make([]string, 0, 6)
	for _, shown := range line.FindAllStringSubmatch(brief.Text, -1) {
		titles = append(titles, shown[1]+": "+shown[2])
	}
	equal(t, "brief", []string{"Dana: A fix", "Dana: A change", "Dana: A feature", "Dana: Second", "Dana: Tidied", "Dana: Decided"}, titles)
}

func TestTheLatestNotesTakeTurnsBySession(t *testing.T) {
	h := newHub(t)
	h.share("dana", []string{"webapp"})
	h.share("omar", nil)
	h.push("dana", "1", 0,
		note("a", "Older session", `,"memory_session_id":"older","type":"discovery"`),
		note("b", "Decided", `,"memory_session_id":"newer","type":"decision"`),
		note("c", "Changed", `,"memory_session_id":"newer","type":"change"`),
		note("d", "Found", `,"memory_session_id":"newer","type":"discovery"`),
		note("e", "Corrected", `,"memory_session_id":"newer","type":"correction"`),
		note("f", "Alone", `,"type":"feature"`),
		note("g", "Other type", `,"memory_session_id":"newer","type":"overconfidence"`),
		note("h", "Private", `,"type":"frustration"`),
		strings.Replace(note("i", "Unshared", `,"type":"decision"`), "webapp", "home", 1))
	equal(t, "sessions", []string{"Corrected", "Alone", "Older session", "Decided", "Changed"}, h.ask("Dana"))
	equal(t, "filter", []string{"Found", "Older session"}, h.ask("Dana type:discovery"))
	h.push("omar", "1", 0,
		note("a", "Omar older", `,"memory_session_id":"older"`),
		note("b", "Omar newer", `,"memory_session_id":"newer"`))
	equal(t, "people take turns", []string{"Omar newer", "Corrected", "Omar older", "Alone", "Older session"}, h.ask("Dana Omar"))
	var answer found
	if err := json.Unmarshal([]byte(h.must(http.MethodPost, "/api/teambrain/search", "omar", map[string]any{"query": "Dana", "limit": 10})), &answer); err != nil {
		t.Fatal(err)
	}
	titles := make([]string, 0, len(answer.Results))
	for _, result := range answer.Results {
		titles = append(titles, result.Title)
	}
	equal(t, "all matching notes", []string{"Corrected", "Alone", "Older session", "Decided", "Changed", "Found", "Other type"}, titles)
	h.push("dana", "1", 9, note("j", "Found later", `,"memory_session_id":"newer","type":"discovery"`))
	if err := json.Unmarshal([]byte(h.must(http.MethodPost, "/api/teambrain/search", "omar", map[string]any{"query": "Dana Omar", "limit": 1})), &answer); err != nil {
		t.Fatal(err)
	}
	if len(answer.Results) != 1 || answer.Results[0].Title != "Corrected" {
		t.Errorf("the latest session speaks first: %+v", answer.Results)
	}
}

func TestGeneralQuestionsListTheLatestSessions(t *testing.T) {
	h := newHub(t)
	h.share("dana", nil)
	h.share("omar", nil)
	h.push("dana", "1", 0, note("a", "Recent kiln work", `,"type":"decision"`), note("b", "Mixed clay", `,"type":"change"`))
	h.push("omar", "1", 0, note("a", "Progress report", `,"type":"change"`))
	equal(t, "Dana working", h.ask("Dana"), h.ask("what is Dana working on"))
	equal(t, "everyone working", h.ask("since:2020-01-01"), h.ask("what is everyone working on"))
	equal(t, "a general word beside a topic", []string{"Progress report"}, h.ask("progress on the plaster"))
	equal(t, "a question without words", []string{}, h.ask("?!"))
}

func TestDecisionsAndFixesRiseInSearch(t *testing.T) {
	h := newHub(t)
	h.share("dana", nil)
	h.share("omar", nil)
	// Equal scores give the later id the better place.
	bodies := make([]string, 0, 30)
	for i := range 30 {
		kind := "discovery"
		switch i {
		case 0, 12, 25:
			kind = "decision"
		case 24:
			kind = "bugfix"
		}
		bodies = append(bodies, note(strconv.Itoa(i), fmt.Sprintf("Kiln %d", i), `,"type":"`+kind+`"`))
	}
	h.push("dana", "1", 0, bodies...)
	h.push("omar", "1", 0, note("a", "Kiln Omar", `,"type":"discovery"`))
	equal(t, "weighted search", []string{"Kiln Omar", "Kiln 29", "Kiln 25", "Kiln 24", "Kiln 28"}, h.ask("kiln"))
	h.push("dana", "1", 30, note("29", "Kiln 29", `,"type":"decision"`))
	var answer found
	if err := json.Unmarshal([]byte(h.must(http.MethodPost, "/api/teambrain/search", "omar", map[string]any{"query": "kiln", "limit": 1})), &answer); err != nil {
		t.Fatal(err)
	}
	if len(answer.Results) != 1 || answer.Results[0].Title != "Kiln Omar" {
		t.Errorf("the first good note keeps its place: %+v", answer.Results)
	}
}

func TestNotesOfOneMomentComeLastWrittenFirst(t *testing.T) {
	h := newHub(t)
	h.share("dana", nil)
	h.push("dana", "1", 0, note("a", "first kite", ""), note("b", "second kite", ""), note("c", "third kite", ""))
	kite := regexp.MustCompile(`\w+ kite`)
	newest := h.must(http.MethodPost, "/api/teambrain/search", "omar", map[string]any{"query": "dana", "limit": 1})
	equal(t, "newest of Dana", []string{"third kite"}, slices.Compact(kite.FindAllString(newest, -1)))
	brief := h.must(http.MethodGet, "/api/teambrain/brief?project=webapp", "omar", nil)
	equal(t, "brief", []string{"third kite", "second kite", "first kite"}, kite.FindAllString(brief, -1))
}

func TestMemoriesComeInPages(t *testing.T) {
	h := newHub(t)
	h.share("dana", nil)
	bodies := make([]string, 0, 51)
	for i := range 51 {
		bodies = append(bodies, note(strconv.Itoa(i), fmt.Sprint("note ", i), ""))
	}
	h.push("dana", "1", 0, bodies...)
	var page struct {
		Memories []struct{} `json:"memories"`
		Next     string     `json:"next"`
	}
	read := func(query string) {
		if err := json.Unmarshal([]byte(h.must(http.MethodGet, "/api/teambrain/cli/memories?"+query, "omar", nil)), &page); err != nil {
			t.Fatal(err)
		}
	}
	read("")
	if len(page.Memories) != 50 || page.Next == "" {
		t.Fatalf("first page: %d notes, next %q", len(page.Memories), page.Next)
	}
	read("before=" + page.Next)
	if len(page.Memories) != 1 {
		t.Errorf("second page: %d notes", len(page.Memories))
	}
	if status, _ := h.call(http.MethodGet, "/api/teambrain/cli/memories?id=99999999", "omar", nil); status != http.StatusNotFound {
		t.Errorf("an unknown note: %d", status)
	}
}

// topics is a model that knows a few words. Words with the same number mean the same.
type topics map[string]int

func (known topics) Question(text string) ([]float32, error) { return known.Note(text) }

func (known topics) Note(text string) ([]float32, error) {
	numbers := make([]float32, 384)
	for word := range strings.FieldsSeq(strings.ToLower(text)) {
		numbers[known[strings.Trim(word, ".,?")]] = 1
	}
	// Number 0 is for words it does not know.
	numbers[0] = 0
	if slices.Max(numbers) == 0 {
		numbers[0] = 1
	}
	return numbers, nil
}

var pottery = topics{"kiln": 1, "furnace": 1, "glaze": 2, "cat": 3, "kitten": 3}

// fill makes every vector that is missing.
func (h *hub) fill() {
	h.Helper()
	ctx, cancel := context.WithTimeout(h.Context(), 10*time.Second)
	defer cancel()
	for {
		made, err := h.store.FillVectors(ctx)
		if err != nil {
			h.Fatal(err)
		}
		if made == 0 {
			return
		}
	}
}

type found struct {
	Results []struct {
		Title string `json:"title"`
	} `json:"results"`
	Text string `json:"text"`
}

func (h *hub) answer(question string) found {
	h.Helper()
	var notes found
	body := h.must(http.MethodPost, "/api/teambrain/search", "omar", map[string]any{"query": question, "limit": 5})
	if err := json.Unmarshal([]byte(body), &notes); err != nil {
		h.Fatal(err)
	}
	return notes
}

// ask returns the titles in the answer to a question.
func (h *hub) ask(question string) []string {
	h.Helper()
	answer := h.answer(question)
	titles := make([]string, 0, len(answer.Results))
	for _, found := range answer.Results {
		titles = append(titles, found.Title)
	}
	return titles
}

func TestAQuestionFindsNotesThatMeanTheSame(t *testing.T) {
	h := newHubWith(t, pottery)
	h.share("dana", nil)
	h.share("omar", nil)
	h.push("dana", "1", 0, note("a", "The furnace is cold", ""), note("b", "A cat", ""))
	h.push("omar", "1", 0, note("a", "Our furnace", ""))
	equal(t, "before there are vectors", []string{}, h.ask("which kiln"))
	h.fill()
	equal(t, "by meaning", []string{"Our furnace", "The furnace is cold"}, h.ask("which kiln"))
	equal(t, "of one person", []string{"The furnace is cold"}, h.ask("which kiln, Dana"))
	equal(t, "a question nobody wrote about", []string{}, h.ask("which glaze"))
	equal(t, "found both ways", "The furnace is cold", h.ask("kiln cold")[0])

	h.push("dana", "1", 2, note("a", "The bowl is cold", ""))
	equal(t, "after an edit, before its vector", []string{"Our furnace"}, h.ask("which kiln"))
	h.fill()
	equal(t, "after an edit", []string{"Our furnace"}, h.ask("which kiln"))
	h.push("dana", "1", 3, note("b", "Day one", `,"narrative":"A cat"`))
	h.fill()
	h.push("dana", "1", 4, note("b", "Day one", `,"narrative":"A cat"`))
	equal(t, "sent again, needs no new vector", []string{"Day one"}, h.ask("which kitten"))
	h.push("dana", "1", 5, note("b", "Day one", `,"narrative":"A glaze"`))
	h.fill()
	equal(t, "after an edit of the text", []string{}, h.ask("which kitten"))
	h.push("dana", "2", 0, note("y", "A furnace with a cat", ""), note("z", "Day two", `,"narrative":"A new furnace"`))
	h.fill()
	equal(t, "after a new epoch", []string{"A furnace with a cat", "Our furnace", "Day two"}, h.ask("which kiln and kitten"))
}

// Omar's older note is the near one. His later note shares one word with the question, and must not speak for him.
func TestEveryoneWithANearNoteIsInTheAnswer(t *testing.T) {
	h := newHubWith(t, pottery)
	h.share("dana", nil)
	h.share("omar", nil)
	h.push("omar", "1", 0, note("a", "Our furnace", ""), note("b", "A cold and very long and rainy day by the river in autumn", ""))
	bodies := make([]string, 0, 8)
	for i := range 8 {
		bodies = append(bodies, note(strconv.Itoa(i), fmt.Sprint("Cold kiln ", i), ""))
	}
	h.push("dana", "1", 0, bodies...)
	h.fill()
	if titles := h.ask("cold kiln"); !slices.Contains(titles, "Our furnace") {
		t.Errorf("the near note of Omar is missing: %q", titles)
	}
}

// A search looks at each person's nearest notes, so that whoever wrote most about a subject does not hide the others.
func TestManyNearerNotesOfOnePersonLeaveRoomForTheOthers(t *testing.T) {
	h := newHubWith(t, pottery)
	h.share("dana", nil)
	h.share("omar", nil)
	h.push("omar", "1", 0, note("a", "A furnace and a glaze", ""))
	bodies := make([]string, 0, 2101)
	bodies = append(bodies, note("a", "A cat", ""))
	for i := range 2100 {
		bodies = append(bodies, note(strconv.Itoa(i), fmt.Sprint("Furnace ", i), ""))
	}
	h.push("dana", "1", 0, bodies...)
	h.fill()
	if titles := h.ask("which kiln"); !slices.Contains(titles, "A furnace and a glaze") {
		t.Errorf("the note of Omar is missing: %q", titles)
	}
	equal(t, "the near one of many", []string{"A cat"}, h.ask("which kitten"))
	h.push("dana", "1", 2101, note("z", "The latest furnace", ""))
	h.fill()
	equal(t, "the latest of many that are as near", "The latest furnace", h.ask("which kiln")[0])
}

// crowd is a model that counts how many questions it reads at once.
type crowd struct {
	topics
	reading, most *atomic.Int32
}

func (m crowd) Question(text string) ([]float32, error) {
	defer m.reading.Add(-1)
	if reading := m.reading.Add(1); reading > m.most.Load() {
		m.most.Store(reading)
	}
	time.Sleep(20 * time.Millisecond)
	return m.topics.Question(text)
}

// Reading a long question takes much memory. A burst of them has to wait for its turn like the searches do.
func TestABurstOfQuestionsIsReadAFewAtATime(t *testing.T) {
	model := crowd{pottery, new(atomic.Int32), new(atomic.Int32)}
	h := newHubWith(t, model)
	var burst sync.WaitGroup
	for range 20 {
		burst.Go(func() {
			if status, answer := h.call(http.MethodPost, "/api/teambrain/search", "omar", map[string]any{"query": "which kiln"}); status != http.StatusOK {
				t.Errorf("%d %s", status, answer)
			}
		})
	}
	burst.Wait()
	if most := model.most.Load(); most < 1 || most > 2 {
		t.Errorf("%d questions were read at once", most)
	}
}

// picky is a model that cannot read some texts.
type picky struct{ topics }

func (m picky) Note(text string) ([]float32, error) {
	if strings.Contains(text, "unreadable") {
		return nil, errors.New("broken")
	}
	return m.topics.Note(text)
}

func (m picky) Question(text string) ([]float32, error) { return m.Note(text) }

func TestAQuestionTheModelCannotReadIsLogged(t *testing.T) {
	h := newHubWith(t, picky{pottery})
	if status, _ := h.call(http.MethodPost, "/api/teambrain/search", "omar", map[string]any{"query": "unreadable kiln"}); status != http.StatusInternalServerError {
		t.Errorf("%d", status)
	}
	if !strings.Contains(h.logs.String(), `"error":"reading a question: broken"`) {
		t.Errorf("the log does not say why:\n%s", h.logs)
	}
}

func TestANoteTheModelCannotReadHoldsUpNoOther(t *testing.T) {
	h := newHubWith(t, picky{pottery})
	h.share("dana", nil)
	h.push("dana", "1", 0, note("a", "An unreadable furnace", ""))
	for _, want := range []struct {
		titles  []string
		failure string
	}{
		// A model that reads nothing may be broken, so the note keeps its place in the queue.
		{[]string{}, "reading note 1: broken"},
		{[]string{"A furnace"}, "reading note 1: broken"},
		{[]string{"A furnace"}, ""},
	} {
		_, err := h.store.FillVectors(t.Context())
		if want.failure == "" && err != nil || want.failure != "" && postgres.ErrorCode(err) != want.failure {
			t.Errorf("%v, want %q", err, want.failure)
		}
		equal(t, "titles", want.titles, h.ask("which kiln"))
		h.push("dana", "1", 1, note("b", "A furnace", ""))
	}
}

// interrupted is a model that is slow enough for something to happen while it reads its first note.
type interrupted struct {
	topics
	happens *func()
}

func (m interrupted) Note(text string) ([]float32, error) {
	if happens := *m.happens; happens != nil {
		*m.happens = nil
		go happens()
		time.Sleep(200 * time.Millisecond)
	}
	return m.topics.Note(text)
}

func TestAVectorNeverLandsOnAnEditedNote(t *testing.T) {
	edited := make(chan struct{})
	var edit func()
	h := newHubWith(t, interrupted{pottery, &edit})
	h.share("dana", nil)
	h.push("dana", "1", 0, note("a", "A furnace", ""))
	edit = func() {
		defer close(edited)
		h.push("dana", "1", 1, note("a", "A cat", ""))
	}
	h.fill()
	<-edited
	h.fill()
	equal(t, "kiln", []string{}, h.ask("which kiln"))
	equal(t, "cat", []string{"A cat"}, h.ask("which cat"))
}

func TestVectorsDoNotWaitForAnEdit(t *testing.T) {
	h := newHubWith(t, pottery)
	h.share("dana", nil)
	h.push("dana", "1", 0, note("a", "A furnace", ""), note("b", "A cat", ""))
	edit, err := h.db.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = edit.Exec(t.Context(), `UPDATE observation SET title = 'A glaze' WHERE title = 'A furnace'`); err != nil {
		t.Fatal(err)
	}
	h.fill()
	equal(t, "cat", []string{"A cat"}, h.ask("which cat"))
	if err = edit.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.fill()
	equal(t, "kiln", []string{}, h.ask("which kiln"))
	equal(t, "glaze", []string{"A glaze"}, h.ask("which glaze"))
}

func TestNotesFromBeforeThereWereVectorsGetOne(t *testing.T) {
	h := newHubWith(t, pottery)
	h.share("dana", []string{"webapp"})
	h.push("dana", "1", 0, note("a", "A furnace", ""), strings.Replace(note("b", "PRIVATE furnace", ""), "webapp", "home", 1))
	if _, err := h.db.Exec(t.Context(), `DELETE FROM embedding`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Migrate(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	h.fill()
	equal(t, "titles", []string{"A furnace"}, h.ask("which kiln"))
	var made int
	if err := h.db.QueryRow(t.Context(), `SELECT count(*) FROM embedding WHERE vector IS NOT NULL`).Scan(&made); err != nil {
		t.Fatal(err)
	}
	equal(t, "both vectors", 2, made)
}

// Only the nearest notes of each person are looked at. Those that teammates cannot read must not be among them.
func TestHiddenNotesTakeNoPlaceAmongTheNearest(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		shared []string
		hide   func(*hub)
	}{
		"never shared":     {[]string{"public"}, func(*hub) {}},
		"shared elsewhere": {[]string{"public"}, func(*hub) {}},
		"no longer shared": {[]string{"public", "webapp"}, func(h *hub) { h.share("dana", []string{"public"}) }},
		"moved to a private project": {[]string{"public", "webapp"}, func(h *hub) {
			h.push("dana", "1", 1002, `{"kind":"mutation","id":"m","mutation":{"op":"remap_project","where":{"project":"webapp"},"fields":{"project":"home"}}}`)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHubWith(t, pottery)
			h.share("dana", tt.shared)
			if name == "shared elsewhere" {
				if err := h.store.Add(t.Context(), "Pottery", []string{"dana"}); err != nil {
					t.Fatal(err)
				}
				var id string
				if err := h.db.QueryRow(t.Context(), `SELECT id::text FROM team WHERE name='Pottery'`).Scan(&id); err != nil {
					t.Fatal(err)
				}
				h.must("POST", "/api/teambrain/cli/membership", "dana", map[string]any{"team_id": id, "broadcasting": true, "projects": []string{"webapp"}})
			}
			bodies := make([]string, 0, 1002)
			bodies = append(bodies, strings.Replace(note("a", "A furnace and a glaze", ""), "webapp", "public", 1))
			for i := range 1001 {
				bodies = append(bodies, note(strconv.Itoa(i), "PRIVATE furnace", ""))
			}
			h.push("dana", "1", 0, bodies...)
			h.fill()
			tt.hide(h)
			h.fill()
			equal(t, "titles", []string{"A furnace and a glaze"}, h.ask("which kiln"))
		})
	}
}

// Whatever changes what a member shares takes the member's lock. Were one of them to go ahead while the member's
// access ends, it would share again what was just hidden.
func TestNothingIsSharedWhileAccessEnds(t *testing.T) {
	for name, change := range map[string]func(context.Context, *postgres.Store, string) error{
		"share": func(ctx context.Context, store *postgres.Store, teamID string) error {
			return store.SetShares(ctx, "dana", teamID, []string{"webapp"})
		},
		"share older notes": func(ctx context.Context, store *postgres.Store, teamID string) error {
			_, err := store.ShareOlder(ctx, "dana", teamID, 7)
			return err
		},
		"open": func(ctx context.Context, store *postgres.Store, _ string) error {
			_, _, err := store.OpenOlder(ctx, "dana", "")
			return err
		},
		"start": func(ctx context.Context, store *postgres.Store, _ string) error {
			_, err := store.Migrate(ctx, "")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, ctx := newHub(t), t.Context()
			h.share("dana", []string{"webapp"})
			yesterday := strconv.FormatInt(time.Now().Add(-24*time.Hour).UnixMilli(), 10)
			h.push("dana", "1", 0, note("a", "new", ""), strings.Replace(note("b", "older", ""), now, `"created_at_epoch":"`+yesterday+`"`, 1))
			end, err := h.db.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, statement := range []string{
				`SELECT pg_advisory_xact_lock(hashtext('dana'))`,
				`DELETE FROM membership WHERE user_id = 'dana'`,
			} {
				if _, err = end.Exec(ctx, statement); err != nil {
					t.Fatal(err)
				}
			}
			changed := make(chan error, 1)
			go func() { changed <- change(ctx, h.store, h.teamID) }()
			h.untilItWaits(end, changed)
			if err = end.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err = <-changed; err != nil && !errors.Is(err, memory.ErrNotFound) && !errors.Is(err, memory.ErrNotSharing) && !errors.Is(err, memory.ErrNotMember) {
				t.Error(err)
			}
			var left string
			if err = h.db.QueryRow(ctx, `SELECT format('%s shares, %s vectors, %s shared notes', (SELECT count(*) FROM share),
				(SELECT count(*) FROM embedding), (SELECT count(*) FROM feed(ARRAY[$1::uuid])))`, h.teamID).Scan(&left); err != nil {
				t.Fatal(err)
			}
			equal(t, "left", "0 shares, 2 vectors, 0 shared notes", left)
		})
	}
}

func TestTheLatestNotesGetTheirVectorsFirst(t *testing.T) {
	h := newHubWith(t, pottery)
	h.share("dana", nil)
	bodies := make([]string, 0, 17)
	for i := range 17 {
		bodies = append(bodies, note(strconv.Itoa(i), fmt.Sprint("Furnace ", i), ""))
	}
	h.push("dana", "1", 0, bodies...)
	if _, err := h.store.FillVectors(t.Context()); err != nil {
		t.Fatal(err)
	}
	equal(t, "the latest", "Furnace 16", h.ask("which kiln")[0])
}

// Joining takes the invite and then the member. Were the others to take them the other way round, each would wait for
// the other.
func TestNothingBlocksAJoin(t *testing.T) {
	for name, change := range map[string]func(context.Context, *postgres.Store, string) error{
		"revoke": func(ctx context.Context, store *postgres.Store, _ string) error {
			return store.Revoke(ctx, "omar")
		},
		"leave": func(ctx context.Context, store *postgres.Store, teamID string) error {
			return store.Leave(ctx, "omar", teamID)
		},
		"invite": func(ctx context.Context, store *postgres.Store, _ string) error {
			return store.Invite(ctx, memory.Member{ID: "omar", Name: "Omar", Role: "member"}, "third invite")
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, ctx := newHub(t), t.Context()
			if err := h.store.Invite(ctx, memory.Member{ID: "omar", Name: "Omar", Role: "member"}, "second invite"); err != nil {
				t.Fatal(err)
			}
			join, err := h.db.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = join.Exec(ctx, `UPDATE invite SET used_at = now() WHERE used_at IS NULL`); err != nil {
				t.Fatal(err)
			}
			changed := make(chan error, 1)
			go func() { changed <- change(ctx, h.store, h.teamID) }()
			h.untilItWaits(join, changed)
			if _, err = join.Exec(ctx, `SET LOCAL lock_timeout = '2s'; UPDATE member SET token_sha256 = token_sha256 WHERE user_id = 'omar'`); err != nil {
				t.Errorf("the member is locked: %v", err)
			}
			if err = join.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err = <-changed; err != nil {
				t.Error(err)
			}
		})
	}
}

func TestServersCanStartTogether(t *testing.T) {
	h := newHub(t)
	if _, err := h.db.Exec(t.Context(), `DELETE FROM membership; DELETE FROM team`); err != nil {
		t.Fatal(err)
	}
	var servers sync.WaitGroup
	for range 5 {
		servers.Go(func() {
			if _, err := h.store.Migrate(t.Context(), "Test team"); err != nil {
				t.Error(err)
			}
		})
	}
	servers.Wait()
	var teams int
	if err := h.db.QueryRow(t.Context(), `SELECT count(*) FROM team`).Scan(&teams); err != nil {
		t.Fatal(err)
	}
	equal(t, "teams", 1, teams)
}

func TestTeamsReadOnlyTheirShares(t *testing.T) {
	folder := os.Getenv("MODEL_DIR")
	if folder == "" && testing.Short() {
		t.Skip("needs MODEL_DIR")
	}
	model, modelErr := embedding.Open(folder)
	if modelErr != nil {
		t.Fatal(modelErr)
	}
	h := newHubWith(t, model)
	ctx := t.Context()
	if err := h.store.Invite(ctx, memory.Member{ID: "ivy", Name: "Ivy", Role: "member"}, "ivy"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Join(ctx, "ivy", "token of ivy"); err != nil {
		t.Fatal(err)
	}
	var team string
	if err := h.store.Add(ctx, "Pottery", []string{"dana", "omar"}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, "SELECT id::text FROM team WHERE name='Pottery'").Scan(&team); err != nil {
		t.Fatal(err)
	}
	h.must("POST", "/api/teambrain/cli/leave", "dana", map[string]any{"team_id": h.teamID})
	h.must("POST", "/api/teambrain/cli/membership", "dana", map[string]any{"team_id": team, "broadcasting": true, "projects": []string{"webapp"}})
	h.push("dana", "1", 0, note("a", "Two animals", `,"narrative":"A quokka met another quokka.","files_read":["pottery/plan.ts"]`), entry("b", `{"task":"Glaze","status":"todo"}`))
	h.fill()
	private := regexp.MustCompile("Dana|Two animals|Glaze|" + team)
	for _, query := range []string{"quokka", "two pets that ran into each other", "Dana", "type:discovery", "file:plan.ts", "note:1", "mortgage rates"} {
		answer := h.must("POST", "/api/teambrain/search", "ivy", map[string]any{"query": query})
		if private.MatchString(answer) {
			t.Errorf("private search: %s", answer)
		}
	}
	for _, path := range []string{"/api/teambrain/cli/memories", "/api/teambrain/cli/board", "/api/teambrain/brief?project=webapp", "/api/teambrain/cli/status"} {
		answer := h.must("GET", path, "ivy", nil)
		if private.MatchString(answer) {
			t.Errorf("private read: %s", answer)
		}
	}
	equal(t, "company seats", true, strings.Contains(h.must("GET", "/api/teambrain/cli/status", "ivy", nil), `"seats_used":2`))
	equal(t, "memories and scopes", `{"memories":[],"next":null,"scopes":[]}`, h.must("GET", "/api/teambrain/cli/memories", "ivy", nil))
	for _, path := range []string{"/api/teambrain/cli/memories?id=1", "/api/teambrain/cli/board?team_id=" + team} {
		status, _ := h.call("GET", path, "ivy", nil)
		equal(t, path, 404, status)
	}
	if _, err := h.db.Exec(ctx, `UPDATE observation SET search = NULL`); err != nil {
		t.Fatal(err)
	}
	answer := h.must("POST", "/api/teambrain/search", "omar", map[string]any{"query": "two pets that ran into each other"})
	if !strings.Contains(answer, "Two animals") {
		t.Fatal(answer)
	}
	hidden := h.must("POST", "/api/teambrain/search", "ivy", map[string]any{"query": "two pets that ran into each other"})
	if private.MatchString(hidden) {
		t.Fatal(hidden)
	}
}

func TestUpgradeKeepsHiddenNotesPrivate(t *testing.T) {
	for _, hidden := range []string{"none", "note", "entry"} {
		t.Run(hidden, func(t *testing.T) {
			h := newHub(t)
			ctx := t.Context()
			_, err := h.db.Exec(ctx, `
				DROP SCHEMA public CASCADE; CREATE SCHEMA public;
				CREATE EXTENSION vector;
				CREATE TABLE team(id uuid PRIMARY KEY DEFAULT gen_random_uuid(),name text NOT NULL);
				CREATE TABLE member(user_id text PRIMARY KEY,display_name text NOT NULL,role text NOT NULL DEFAULT 'member',
					token_sha256 text UNIQUE,active boolean NOT NULL DEFAULT true);
				CREATE TABLE share(user_id text NOT NULL REFERENCES member,project_key text NOT NULL,
					since timestamptz NOT NULL DEFAULT now(),PRIMARY KEY(user_id,project_key));
				CREATE SEQUENCE feed_id;
				CREATE TABLE observation(id bigint PRIMARY KEY DEFAULT nextval('feed_id'),user_id text NOT NULL REFERENCES member,
					doc_id text NOT NULL,memory_session_id text,project text NOT NULL,project_key text NOT NULL,merged_into_project text,
					type text NOT NULL,title text NOT NULL,narrative text,created_at timestamptz NOT NULL,shared_at timestamptz,
					search tsvector,UNIQUE(user_id,doc_id));
				CREATE TABLE work_entry(id bigint PRIMARY KEY DEFAULT nextval('feed_id'),user_id text NOT NULL REFERENCES member,
					doc_id text NOT NULL,project text NOT NULL,project_key text NOT NULL,list_name text NOT NULL,fields jsonb NOT NULL,
					created_at timestamptz NOT NULL,shared_at timestamptz,UNIQUE(user_id,doc_id));
				CREATE TABLE embedding(note_id bigint PRIMARY KEY REFERENCES observation ON DELETE CASCADE,user_id text NOT NULL,
					vector halfvec(384),bits bit(384) GENERATED ALWAYS AS (binary_quantize(vector)::bit(384)) STORED);
				CREATE VIEW feed AS SELECT o.*,m.display_name FROM observation o JOIN member m USING(user_id)
					WHERE active AND shared_at IS NOT NULL;
				CREATE FUNCTION filtered(timestamptz,text[],text[]) RETURNS SETOF feed LANGUAGE sql STABLE AS $$ SELECT * FROM feed $$;
				CREATE VIEW work_feed AS SELECT w.*,m.display_name FROM work_entry w JOIN member m USING(user_id)
					WHERE active AND shared_at IS NOT NULL;
				INSERT INTO team(id,name) VALUES ('`+h.teamID+`','Test team');
				INSERT INTO member(user_id,display_name,token_sha256) VALUES
					('dana','Dana',encode(sha256('token of dana'),'hex')),('omar','Omar',encode(sha256('token of omar'),'hex'));
				INSERT INTO member(user_id,display_name,token_sha256,active) VALUES ('ivy','Ivy',encode(sha256('token of ivy'),'hex'),false);
 INSERT INTO share VALUES ('dana','webapp','2000-01-01');
				INSERT INTO observation(user_id,doc_id,project,project_key,type,title,created_at,shared_at) VALUES
					('dana','a','webapp','webapp','discovery','Older','2020-01-01',now()),
					('dana','b','webapp','webapp','discovery','Middle','2021-01-01',now()),
					('dana','c','webapp','webapp','discovery','Latest','2022-01-01',now());
				INSERT INTO embedding(note_id,user_id,vector) SELECT id,user_id,array_fill(1::real,ARRAY[384])::halfvec(384) FROM observation;
                INSERT INTO work_entry(user_id,doc_id,project,project_key,list_name,fields,created_at,shared_at)
                    VALUES ('dana','w','webapp','webapp','pottery','{"task":"Shape a bowl"}','2021-06-01',now());
			`)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"Latest", "Middle", "Older"}
			cutoff := "2000-01-01"
			switch hidden {
			case "note":
				if _, err = h.db.Exec(ctx, `UPDATE observation SET shared_at=NULL WHERE doc_id='b'; DELETE FROM embedding WHERE note_id=2`); err != nil {
					t.Fatal(err)
				}
				cutoff = "2021-01-01 00:00:00.000001"
				want = []string{"Latest"}
			case "entry":
				if _, err = h.db.Exec(ctx, `UPDATE work_entry SET shared_at=NULL`); err != nil {
					t.Fatal(err)
				}
				cutoff = "2021-06-01 00:00:00.000001"
				want = []string{"Latest"}
			}
			for range 2 {
				team, migrateErr := h.store.Migrate(ctx, "other")
				if migrateErr != nil {
					t.Fatal(migrateErr)
				}
				equal(t, "company", h.teamID, team.ID)
				equal(t, "visible", want, h.titles())
				var same bool
				if err = h.db.QueryRow(ctx, `SELECT since=$1::timestamptz FROM share`, cutoff).Scan(&same); err != nil {
					t.Fatal(err)
				}
				equal(t, "cutoff", true, same)
				status, _ := h.call("GET", "/internal/verify", "ivy", nil)
				equal(t, "inactive token", 401, status)
				equal(t, "inactive status", `{"teams":[]}`, h.must("GET", "/api/teambrain/cli/status", "ivy", nil))
				if err = h.db.QueryRow(ctx, `SELECT vector = array_fill(1::real,ARRAY[384])::halfvec(384) FROM embedding WHERE note_id=1`).Scan(&same); err != nil {
					t.Fatal(err)
				}
				equal(t, "old vector", true, same)
				board := h.must("GET", "/api/teambrain/cli/board", "omar", nil)
				equal(t, "work entry visible", hidden != "entry", strings.Contains(board, "Shape a bowl"))
				var notes, shares, members, vectors int
				if err = h.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM observation),(SELECT count(*) FROM share),
					(SELECT count(*) FROM member),(SELECT count(*) FROM embedding)`).Scan(&notes, &shares, &members, &vectors); err != nil {
					t.Fatal(err)
				}
				equal(t, "kept", []int{3, 1, 3, 3}, []int{notes, shares, members, vectors})
			}
		})
	}
}

func TestSharingWithTwoTeams(t *testing.T) {
	h := newHub(t)
	ctx := t.Context()
	if err := h.store.Add(ctx, "Pottery", []string{"dana", "omar", "dana"}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Add(ctx, "Pottery", []string{"dana", "omar"}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Add(ctx, "Unknown", []string{"dana", "ivy"}); err == nil || !strings.Contains(err.Error(), "ivy") {
		t.Fatalf("unknown person: %v", err)
	}
	var unknown bool
	if err := h.db.QueryRow(ctx, `SELECT EXISTS (SELECT FROM team WHERE name='Unknown')`).Scan(&unknown); err != nil {
		t.Fatal(err)
	}
	equal(t, "no team after unknown member", false, unknown)
	var team string
	if err := h.db.QueryRow(ctx, `SELECT id::text FROM team WHERE name='Pottery'`).Scan(&team); err != nil {
		t.Fatal(err)
	}
	share := func(id string, projects any) {
		h.must("POST", "/api/teambrain/cli/membership", "dana", map[string]any{"team_id": id, "broadcasting": true, "projects": projects})
	}
	share(h.teamID, []string{"webapp"})
	share(team, []string{"webapp"})
	var status struct {
		Teams []struct {
			ID       string   `json:"id"`
			Seats    int      `json:"seats_used"`
			Projects []string `json:"projects"`
		} `json:"teams"`
	}
	if err := json.Unmarshal([]byte(h.must("GET", "/api/teambrain/cli/status", "dana", nil)), &status); err != nil {
		t.Fatal(err)
	}
	if len(status.Teams) != 2 {
		t.Fatalf("status: %+v", status)
	}
	equal(t, "oldest first", h.teamID, status.Teams[0].ID)
	equal(t, "second team", team, status.Teams[1].ID)
	equal(t, "seats", 2, status.Teams[1].Seats)
	equal(t, "projects", []string{"webapp"}, status.Teams[1].Projects)
	written := strconv.FormatInt(time.Now().UnixMilli()+1, 10)
	time.Sleep(3 * time.Millisecond)
	h.push("dana", "1", 0, strings.Replace(note("a", "Kiln", ""), now, `"created_at_epoch":"`+written+`"`, 1))
	equal(t, "company", []string{"Kiln"}, h.find("team_id="+h.teamID))
	equal(t, "pottery", []string{"Kiln"}, h.find("team_id="+team))
	equal(t, "union", []string{"Kiln"}, h.titles())
	share(team, []string{})
	equal(t, "company", []string{"Kiln"}, h.find("team_id="+h.teamID))
	equal(t, "pottery", []string{}, h.find("team_id="+team))
	share(team, []string{"webapp"})
	equal(t, "sharing again", []string{}, h.find("team_id="+team))
	filled := h.must("POST", "/api/teambrain/cli/backfill", "dana", map[string]any{"team_id": team, "days": 1})
	if !strings.Contains(filled, `"copied":1`) || !strings.Contains(filled, `"truncated":false`) {
		t.Fatal(filled)
	}
	again := h.must("POST", "/api/teambrain/cli/backfill", "dana", map[string]any{"team_id": team, "days": 1})
	if !strings.Contains(again, `"copied":0`) {
		t.Fatal(again)
	}
	equal(t, "backfill", []string{"Kiln"}, h.find("team_id="+team))
	h.must("POST", "/api/teambrain/cli/leave", "dana", map[string]any{"team_id": team})
	equal(t, "company after leaving", []string{"Kiln"}, h.find("team_id="+h.teamID))
	equal(t, "pottery after leaving", []string{}, h.find("team_id="+team))
	if err := h.store.Add(ctx, "Pottery", []string{"dana"}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Remove(ctx, "Pottery", "dana"); err != nil {
		t.Fatal(err)
	}
	equal(t, "company after remove", []string{"Kiln"}, h.find("team_id="+h.teamID))
	if err := h.store.Remove(ctx, "Test team", "dana"); err == nil || !strings.Contains(err.Error(), "revoke") {
		t.Fatalf("last team: %v", err)
	}
}

func TestSharingAgainKeepsFutureDatedNotesPrivate(t *testing.T) {
	h := newHub(t)
	h.share("dana", []string{"webapp"})
	h.push("dana", "1", 0, strings.Replace(note("a", "Clock ahead", ""), now, `"created_at_epoch":"4102444800000"`, 1))
	equal(t, "shared", []string{"Clock ahead"}, h.titles())
	h.share("dana", []string{})
	h.share("dana", []string{"webapp"})
	equal(t, "taken back", []string{}, h.titles())
}

func TestTeamMustBeNamedForChanges(t *testing.T) {
	h := newHub(t)
	if err := h.store.Add(t.Context(), "Pottery", []string{"dana"}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"membership", "backfill", "leave"} {
		for _, query := range []string{"", "?team_id=another"} {
			change := map[string]any{"broadcasting": true, "projects": []string{"webapp"}, "days": 1}
			if query != "" {
				change["team_id"] = h.teamID
			}
			status, body := h.call("POST", "/api/teambrain/cli/"+path+query, "dana", change)
			equal(t, path+query, 400, status)
			if !strings.Contains(body, "team_required") {
				t.Error(body)
			}
		}
	}
}

func TestClockAheadAndLongPrivateType(t *testing.T) {
	h := newHub(t)
	h.share("dana", nil)
	h.push("dana", "1", 0, strings.Replace(note("a", "Clock ahead", ""), now, `"created_at_epoch":"4102444800000"`, 1), note("b", "Private", `,"type":"`+strings.Repeat("x", 110)+`sensitive"`), strings.Replace(entry("w", `{"task":"Shape bowl"}`), now, `"created_at_epoch":"4102444800000"`, 1))
	var future int
	if err := h.db.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM observation WHERE created_at > now()) + (SELECT count(*) FROM work_entry WHERE created_at > now())`).Scan(&future); err != nil {
		t.Fatal(err)
	}
	equal(t, "future", 0, future)
	equal(t, "visible", []string{"Clock ahead"}, h.titles())
}

func TestOpenUnknownTeam(t *testing.T) {
	h := newHub(t)
	_, _, err := h.store.OpenOlder(t.Context(), "dana", "Pottery")
	if !errors.Is(err, memory.ErrNotFound) || !strings.Contains(err.Error(), "Pottery") {
		t.Errorf("unknown team: %v", err)
	}
}

func TestInviteWaitsForMember(t *testing.T) {
	h := newHub(t)
	tx, err := h.db.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err = tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock(hashtext('dana'))`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- h.store.Invite(t.Context(), memory.Member{ID: "dana", Name: "Dana", Role: "owner"}, "new invite")
	}()
	h.untilItWaits(tx, done)
	if len(done) > 0 {
		t.Error("invite did not wait for member")
	}
	if err = tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}

func TestTeamHeaders(t *testing.T) {
	h := newHub(t)
	if err := h.store.Add(t.Context(), "Pottery", []string{"dana"}); err != nil {
		t.Fatal(err)
	}
	var team string
	if err := h.db.QueryRow(t.Context(), `SELECT id::text FROM team WHERE name='Pottery'`).Scan(&team); err != nil {
		t.Fatal(err)
	}
	header := http.Header{"Authorization": {"Bearer token of dana"}, "X-User-Id": {"dana"}}
	path := "/api/teambrain/cli/board"
	_, _, headers := h.sendWithHeaders("GET", path, header, nil)
	equal(t, "union header", "", headers.Get("X-Cmem-Team-Id"))
	_, _, headers = h.sendWithHeaders("GET", path+"?team_id="+team, header, nil)
	equal(t, "named header", team, headers.Get("X-Cmem-Team-Id"))
	status, _, headers := h.sendWithHeaders("POST", "/api/teambrain/cli/membership?team_id=", header, map[string]any{"team_id": team, "broadcasting": true, "projects": []string{"webapp"}})
	equal(t, "body team", 200, status)
	equal(t, "body header", team, headers.Get("X-Cmem-Team-Id"))
	header.Set("Authorization", "Bearer token of omar")
	header.Set("X-User-Id", "omar")
	status, body, headers := h.sendWithHeaders("GET", path+"?team_id="+team, header, nil)
	unknownStatus, unknownBody, unknownHeaders := h.sendWithHeaders("GET", path+"?team_id=00000000-0000-0000-0000-000000000000", header, nil)
	equal(t, "refused", 404, status)
	equal(t, "same status", status, unknownStatus)
	// The two fields of a refusal come in any order.
	equal(t, "same body", []bool{true, true}, []bool{strings.Contains(body, "not_a_member"), strings.Contains(unknownBody, "not_a_member")})
	equal(t, "same length", len(body), len(unknownBody))
	headers.Del("Date")
	unknownHeaders.Del("Date")
	equal(t, "same headers", headers, unknownHeaders)
}

func TestOpenOlderInOneTeam(t *testing.T) {
	h := newHub(t)
	ctx := t.Context()
	h.push("dana", "1", 0, note("a", "Old bowl", ""), entry("b", `{"task":"Shape bowl","status":"todo"}`))
	if err := h.store.Add(ctx, "Pottery", []string{"dana", "omar"}); err != nil {
		t.Fatal(err)
	}
	var team string
	if err := h.db.QueryRow(ctx, `SELECT id::text FROM team WHERE name='Pottery'`).Scan(&team); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{h.teamID, team} {
		h.must("POST", "/api/teambrain/cli/membership", "dana", map[string]any{"team_id": id, "broadcasting": true, "projects": []string{"webapp"}})
	}
	notes, entries, err := h.store.OpenOlder(ctx, "dana", "Pottery")
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "opened", []int64{1, 1}, []int64{notes, entries})
	equal(t, "company", []string{}, h.find("team_id="+h.teamID))
	equal(t, "pottery", []string{"Old bowl"}, h.find("team_id="+team))
	for _, id := range []string{h.teamID, team} {
		board := h.must("GET", "/api/teambrain/cli/board?team_id="+id, "omar", nil)
		equal(t, "board "+id, id == team, strings.Contains(board, "Shape bowl"))
	}
}

// Postgres expects to meet any word soon and would read note after note for one that nobody wrote.
func TestAWordNobodyWroteDoesNotReadEveryNote(t *testing.T) {
	h := newHub(t)
	h.share("dana", nil)
	if _, err := h.db.Exec(t.Context(), `
		INSERT INTO observation (user_id, doc_id, project, project_key, type, title, created_at, search)
		SELECT 'dana', n::text, 'webapp', 'webapp', 'decision', 'Kiln ' || n, now(),
			to_tsvector('english', 'Kiln ' || n || (SELECT string_agg(' ' || md5((n * word)::text), '') FROM generate_series(1, 20) word))
		FROM generate_series(1, 20000) n`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(t.Context(), `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	search, err := os.ReadFile("../../gateway/postgres/search.sql")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := h.db.Query(t.Context(), "EXPLAIN "+string(search), "furnace", []string{}, 10, nil, nil, nil, nil, []string{h.teamID})
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if plan := strings.Join(lines, "\n"); regexp.MustCompile(`Seq Scan on observation.*\n +Filter: .*search @@`).MatchString(plan) {
		t.Fatal(plan)
	}
}

func TestFeedInlines(t *testing.T) {
	h := newHub(t)
	for _, query := range []string{
		`EXPLAIN SELECT id FROM feed(ARRAY[$1::uuid])`,
		`EXPLAIN SELECT id FROM feed(ARRAY[$1::uuid], NULL, NULL, ARRAY['glaze.go'])`,
	} {
		rows, err := h.db.Query(t.Context(), query, h.teamID)
		if err != nil {
			t.Fatal(err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		plan := strings.Join(lines, "\n")
		t.Log(plan)
		if strings.Contains(plan, "Function Scan on feed") {
			t.Fatal("feed did not inline")
		}
		equal(t, "file filter", strings.Contains(query, "glaze.go"), strings.Contains(plan, "detail"))
	}
}

func TestJoinTakesMemberLock(t *testing.T) {
	h, ctx := newHub(t), t.Context()
	if err := h.store.Invite(ctx, memory.Member{ID: "omar", Name: "Omar", Role: "member"}, "second invite"); err != nil {
		t.Fatal(err)
	}
	tx, err := h.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('omar'))`); err != nil {
		t.Fatal(err)
	}
	changed := make(chan error, 1)
	go func() { _, joinErr := h.store.Join(ctx, "second invite", "new token"); changed <- joinErr }()
	h.untilItWaits(tx, changed)
	if len(changed) != 0 {
		t.Error("join bypassed member lock")
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-changed; err != nil {
		t.Fatal(err)
	}
}
