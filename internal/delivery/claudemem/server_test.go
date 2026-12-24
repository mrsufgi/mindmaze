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
	store, err := postgres.Open(ctx, address.String())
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
	sync, err := h.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sync.Exec(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
		t.Fatal(err)
	}
	if _, err = sync.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('dana'))`); err != nil {
		t.Fatal(err)
	}
	revoked := make(chan error, 1)
	go func() { revoked <- h.store.Revoke(ctx, "dana") }()
	for waiting := false; !waiting; {
		if err = sync.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_locks WHERE locktype = 'advisory' AND NOT granted)`).
			Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = sync.Exec(ctx, `SELECT FROM member WHERE user_id = 'dana' FOR KEY SHARE`); err != nil {
		t.Errorf("revoke holds the row the sync needs: %v", err)
	}
	if err = sync.Rollback(ctx); err != nil {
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
