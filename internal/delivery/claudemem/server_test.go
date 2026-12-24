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
	listener := httptest.NewServer(claudemem.New(store, team, "http://hub.test", secret, log).Handler())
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
	var sent []byte
	if body != nil {
		var err error
		if sent, err = json.Marshal(body); err != nil {
			h.Fatal(err)
		}
	}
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
	return response.StatusCode, string(received)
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
	for i, body := range bodies {
		ops = append(ops, op{Seq: after + int64(i) + 1, Body: body})
	}
	return h.send(http.MethodPost, "/internal/project", http.Header{"Authorization": {"Bearer " + secret}}, map[string]any{
		"user_id": member, "epoch": epoch, "ops": ops,
		"from_seq_exclusive": strconv.FormatInt(after, 10), "through_seq": strconv.FormatInt(after+int64(len(ops)), 10),
	})
}

const now = `"created_at_epoch":"4102444800000"` // In 2100, after every share.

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
	if err := h.store.SetShares(t.Context(), "dana", nil); err != nil {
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
}

// A slow page is sent again and again. If the end of the caller's patience undid it, it would never be saved.
func TestAChangeIsSavedAfterTheCallerGaveUp(t *testing.T) {
	for name, change := range map[string]struct {
		run  func(context.Context, *postgres.Store) error
		want []string
	}{
		"a page": {func(ctx context.Context, store *postgres.Store) error {
			_, err := store.Apply(ctx, memory.Page{MemberID: "dana", Epoch: "1", After: 1, Through: 2, Changes: []memory.Change{{
				Seq: 2, SaveNote: &memory.Draft{DocID: "b", Project: "webapp", Type: "bugfix", Title: "slow", WrittenAt: time.Now()},
			}}})
			return err
		}, []string{"slow", "early"}},
		"no more sharing": {func(ctx context.Context, store *postgres.Store) error {
			return store.SetShares(ctx, "dana", nil)
		}, []string{}},
		"leaving": {func(ctx context.Context, store *postgres.Store) error { return store.Leave(ctx, "dana") }, []string{}},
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
			go func() { changed <- change.run(impatient, h.store) }()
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
	// As many as an answer has places, and newer than the decision teammates can read.
	for i := range int64(5) {
		h.push("dana", "1", i, strings.Replace(
			note(fmt.Sprint("p", i), "Dana's private kiln", `,"type":"decision","files_read":["src/glaze.go"]`), "webapp", "home", 1))
	}
	h.push("dana", "1", 5,
		strings.Replace(note("a", "Dana's old kiln decision", `,"type":"decision","files_read":["src/glaze.go"]`), now, `"created_at_epoch":"4099766400000"`, 1),
		note("b", "Dana's kiln change", `,"type":"change"`))
	h.push("omar", "1", 0, note("a", "Omar's kiln decision", `,"type":"Decision","facts":["Cobalt"],"files_read":["src/glaze.go"]`))
	h.fill()
	for filters, want := range map[string][]string{
		"type:decision":                      {"Dana's old kiln decision", "Omar's kiln decision"},
		"type:decision type:change":          {"Dana's kiln change", "Dana's old kiln decision", "Omar's kiln decision"},
		"type:unknown":                       {},
		"since:2099-12-31":                   {"Dana's kiln change", "Omar's kiln decision"},
		"since:1h":                           {"Dana's kiln change", "Dana's old kiln decision", "Omar's kiln decision"},
		"file:glaze.go":                      {"Dana's old kiln decision", "Omar's kiln decision"},
		"file:src/glaze.go since:2099-12-31": {"Omar's kiln decision"},
		"type:decision since:2099-12-31":     {"Omar's kiln decision"},
		"type:decision Dana":                 {"Dana's old kiln decision"},
		"type:change since:2099-12-31 Omar":  {},
		"file:glaze.go type:decision Dana":   {"Dana's old kiln decision"},
		"file:glaze.go type:change":          {},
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
	session := `,"memory_session_id":"s1"`
	h.push("omar", "1", 0, note("a", "Of Omar", session))
	h.push("dana", "1", 0,
		note("a", "Day of the kiln", session+`,"subtitle":"Before the edit","facts":["Before the edit"]`),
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
			strings.Replace(before, now, fmt.Sprintf(`"created_at_epoch":"%d"`, 4102444700000+i), 1),
			note(fmt.Sprint("after", i), fmt.Sprint("After ", i), session))
	}
	h.push("dana", "1", 6, around...)
	ids := map[string]string{}
	rows, _ := h.db.Query(t.Context(), `SELECT title, id::text FROM observation`)
	var title, id string
	if _, err := pgx.ForEachRow(rows, []any{&title, &id}, func() error { ids[title] = id; return nil }); err != nil {
		t.Fatal(err)
	}

	want := `Dana:
#0 2100-01-01 [decision] Day of the kiln · webapp
  A subtitle
  The whole text.
  - One fact
  file:src/glaze.go
  file:src/kiln.go

In the same session:
- #0 2099-12-31 [discovery] Before 1
- #0 2099-12-31 [discovery] Before 2
- #0 2099-12-31 [discovery] Before 3
- #0 2099-12-31 [discovery] Before 4
- #0 2099-12-31 [discovery] Before 5
- #0 is this note
- #0 2100-01-01 [discovery] After 0
- #0 2100-01-01 [discovery] After 1
- #0 2100-01-01 [discovery] After 2
- #0 2100-01-01 [discovery] After 3
- #0 2100-01-01 [discovery] After 4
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
	var bodies []string
	write := func(session, noteType, title string) {
		id := strconv.Itoa(len(bodies))
		at := `"created_at_epoch":"` + strconv.Itoa(4102444800000+1000*len(bodies)) + `"`
		bodies = append(bodies, strings.Replace(note(id, title, `,"type":"`+noteType+`","memory_session_id":"`+session+`"`), now, at, 1))
	}
	write("other", "decision", "An older decision")
	write("other", "decision", "Decided")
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
	write("site", "decision", "Of another project")
	bodies[len(bodies)-1] = strings.Replace(bodies[len(bodies)-1], "webapp", "site", 1)
	h.push("dana", "1", 0, bodies...)
	if _, err := h.db.Exec(t.Context(), `UPDATE observation SET shared_at = NULL WHERE title LIKE 'From before%'`); err != nil {
		t.Fatal(err)
	}
	h.push("omar", "1", 0, note("a", "Omar's own", `,"type":"decision"`))
	var brief found
	if err := json.Unmarshal([]byte(h.must(http.MethodGet, "/api/teambrain/brief?project=WebApp/branch", "omar", nil)), &brief); err != nil {
		t.Fatal(err)
	}
	line := regexp.MustCompile(`(?m)^- (\w+): #\d+ 2100-01-01 \[\w+\] (.*)$`)
	titles := make([]string, 0, 6)
	for _, shown := range line.FindAllStringSubmatch(brief.Text, -1) {
		titles = append(titles, shown[1]+": "+shown[2])
	}
	equal(t, "brief", []string{"Dana: A fix", "Dana: A change", "Dana: A feature", "Dana: Second", "Dana: Tidied", "Dana: Decided"}, titles)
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
}

// Only the nearest notes of each person are looked at. Those that teammates cannot read must not be among them.
func TestHiddenNotesTakeNoPlaceAmongTheNearest(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		shared []string
		hide   func(*hub)
	}{
		"never shared":     {[]string{"public"}, func(*hub) {}},
		"no longer shared": {[]string{"public", "webapp"}, func(h *hub) { h.share("dana", []string{"public"}) }},
		"moved to a private project": {[]string{"public", "webapp"}, func(h *hub) {
			h.push("dana", "1", 1002, `{"kind":"mutation","id":"m","mutation":{"op":"remap_project","where":{"project":"webapp"},"fields":{"project":"home"}}}`)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHubWith(t, pottery)
			h.share("dana", tt.shared)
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
	for name, change := range map[string]func(context.Context, *postgres.Store) error{
		"share": func(ctx context.Context, store *postgres.Store) error {
			return store.SetShares(ctx, "dana", []string{"webapp"})
		},
		"share older notes": func(ctx context.Context, store *postgres.Store) error {
			_, err := store.ShareOlder(ctx, "dana", 7)
			return err
		},
		"open": func(ctx context.Context, store *postgres.Store) error {
			_, _, err := store.OpenOlder(ctx, "dana")
			return err
		},
		"start": func(ctx context.Context, store *postgres.Store) error {
			_, err := store.Migrate(ctx, "")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, ctx := newHub(t), t.Context()
			h.share("dana", []string{"webapp"})
			yesterday := strconv.FormatInt(time.Now().Add(-24*time.Hour).UnixMilli(), 10)
			h.push("dana", "1", 0, note("a", "new", ""), strings.Replace(note("b", "older", ""), "4102444800000", yesterday, 1))
			// As in a database from before there were vectors.
			if _, err := h.db.Exec(ctx, `DELETE FROM embedding`); err != nil {
				t.Fatal(err)
			}
			end, err := h.db.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, statement := range []string{
				`SELECT pg_advisory_xact_lock(hashtext('dana'))`,
				`UPDATE member SET active = false WHERE user_id = 'dana'`,
				`DELETE FROM share`,
				`UPDATE observation SET shared_at = NULL`,
			} {
				if _, err = end.Exec(ctx, statement); err != nil {
					t.Fatal(err)
				}
			}
			changed := make(chan error, 1)
			go func() { changed <- change(ctx, h.store) }()
			h.untilItWaits(end, changed)
			if err = end.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err = <-changed; err != nil && !errors.Is(err, memory.ErrNotFound) && !errors.Is(err, memory.ErrNotSharing) {
				t.Error(err)
			}
			var left string
			if err = h.db.QueryRow(ctx, `SELECT format('%s shares, %s vectors, %s shared notes', (SELECT count(*) FROM share),
				(SELECT count(*) FROM embedding), (SELECT count(*) FROM observation WHERE shared_at IS NOT NULL))`).Scan(&left); err != nil {
				t.Fatal(err)
			}
			equal(t, "left", "0 shares, 0 vectors, 0 shared notes", left)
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
	for name, change := range map[string]func(context.Context, *postgres.Store) error{
		"revoke": func(ctx context.Context, store *postgres.Store) error { return store.Revoke(ctx, "omar") },
		"leave":  func(ctx context.Context, store *postgres.Store) error { return store.Leave(ctx, "omar") },
		"invite": func(ctx context.Context, store *postgres.Store) error {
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
			go func() { changed <- change(ctx, h.store) }()
			h.untilItWaits(join, changed)
			if _, err = join.Exec(ctx, `SET LOCAL lock_timeout = '2s'; UPDATE member SET active = true WHERE user_id = 'omar'`); err != nil {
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
	if _, err := h.db.Exec(t.Context(), `DELETE FROM team`); err != nil {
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
