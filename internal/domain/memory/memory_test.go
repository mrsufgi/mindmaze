package memory_test

import (
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/google/go-cmp/cmp"

	"github.com/mrsufgi/mindmaze/internal/domain/memory"
)

func TestABriefIsCutAsClientsCountAndKeepsCharactersWhole(t *testing.T) {
	for _, tt := range []struct {
		title string
		room  int
		want  string
	}{
		{"short", 10, "short"},
		{"abcdef", 3, "abc"},
		{"שלום", 2, "של"},
		{"a😀b", 2, "a"}, // The face takes two units.
		{"a😀b", 3, "a😀"},
	} {
		start := "- Dana, 2026-03-04: [bugfix] "
		note := memory.Note{Author: "Dana", Type: "bugfix", Title: tt.title, WrittenAt: time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)}
		if got := memory.Brief([]memory.Note{note}, len(start)+tt.room); got != start+tt.want {
			t.Errorf("with room for %d of %q the brief is %q", tt.room, tt.title, got)
		}
	}
}

func TestANoteCannotAddALineInAnotherName(t *testing.T) {
	brief := memory.Brief([]memory.Note{{Author: "Dana", Type: "x]\n- Omar: [decision", Title: "one\ntwo"}}, 1000)
	if strings.Contains(brief, "\n") {
		t.Errorf("one note takes more than one line:\n%s", brief)
	}
}

func TestWorktreesOfOneProjectShareAKey(t *testing.T) {
	for name, want := range map[string]string{"WebApp /x": "webapp", "webapp/fix-login": "webapp", "/srv/app": "", "*": "*"} {
		if got := memory.ProjectKey(name); got != want {
			t.Errorf("ProjectKey(%q) = %q, want %q", name, got, want)
		}
	}
}

var (
	dana  = memory.Member{ID: "d", Name: "Dana Levi", Active: true, Shares: true}
	omar  = memory.Member{ID: "o", Name: "Omar", Active: true, Shares: true}
	quiet = memory.Member{ID: "q", Name: "Quiet", Active: true}
	team  = []memory.Member{dana, omar, quiet}
)

func TestAQuestionLosesTheNamesAndKeepsPathsWhole(t *testing.T) {
	for _, tt := range []struct {
		text, topic string
		named       []string
	}{
		{"why did Dana change src/cache.ts?", "why did change src/cache.ts?", []string{"d"}},
		{"DANA's cache, and omar", "cache, and", []string{"d", "o"}},
		{"Dana Levi", "", []string{"d"}},
		{"a <Suspense>\x00 b", "Suspense", []string{}},
		{"danali", "danali", []string{}},
		{"?!", "", []string{}},
	} {
		question := memory.ParseQuestion(tt.text, team)
		if diff := cmp.Diff(tt.named, question.NamedIDs()); diff != "" {
			t.Errorf("%q names the wrong members (-want +got):\n%s", tt.text, diff)
		}
		if question.Topic != tt.topic {
			t.Errorf("%q is about %q, want %q", tt.text, question.Topic, tt.topic)
		}
	}
}

func TestTheAnswerSaysWhoHasNothing(t *testing.T) {
	notes := []memory.Note{{AuthorID: "o"}}
	all := memory.ParseQuestion("cache", team)
	if diff := cmp.Diff([]string{"Dana Levi"}, all.Silent(notes, 10)); diff != "" {
		t.Errorf("silent (-want +got):\n%s", diff)
	}
	if got := all.Silent(notes, 1); got != nil {
		t.Errorf("with room for one note, %v cannot be called silent", got)
	}
	if got := memory.ParseQuestion("omar cache", team).Silent(notes, 10); got != nil {
		t.Errorf("nobody asked about %v", got)
	}
}

func TestAnAnswerIsGroupedByAuthorAndFits(t *testing.T) {
	at := time.Date(2026, 3, 4, 23, 30, 0, 0, time.FixedZone("", -3600))
	answer := memory.Answer{Silent: []string{"Quiet"}, Notes: []memory.Note{
		{ID: "3", AuthorID: "d", Author: "Dana", Project: "webapp", Type: "bugfix", Title: "First\n title", WrittenAt: at, Narrative: "Why\u00a0it broke."},
		{ID: "2", AuthorID: "o", Author: "Omar", Project: "webapp", Type: "discovery", Title: "Second", WrittenAt: at},
		{ID: "1", AuthorID: "d", Author: "Dana", Project: "webapp", Type: "bugfix", Title: "Third", WrittenAt: at},
	}}
	want := `Dana:
#3 2026-03-05 [bugfix] First title · webapp
  Why it broke.
#1 2026-03-05 [bugfix] Third · webapp

Omar:
#2 2026-03-05 [discovery] Second · webapp

No close match: Quiet.

A name is whose session wrote the note. Most notes are what their agent found, not their opinion.`
	if diff := cmp.Diff(want, answer.Text(8000)); diff != "" {
		t.Errorf("answer (-want +got):\n%s", diff)
	}

	long := memory.Answer{}
	for range 50 {
		long.Notes = append(long.Notes, memory.Note{
			ID: "1234567", AuthorID: "d", Author: "Dana", Project: strings.Repeat("p", 90), Type: "discovery",
			Title: strings.Repeat("😀 title ", 60), Narrative: strings.Repeat("text ", 400), WrittenAt: at,
		})
	}
	for i := range long.Notes {
		// The worst case is a new author for every note.
		long.Notes[i].AuthorID, long.Notes[i].Author = strconv.Itoa(i), "Dana the "+strconv.Itoa(i)
	}
	text := long.Text(8000)
	if units := len(utf16.Encode([]rune(text))); units > 8000 {
		t.Errorf("the answer has %d units", units)
	}
	if shown := strings.Count(text, "#1234567"); shown != 50 {
		t.Errorf("the answer shows %d of 50 notes", shown)
	}
	if got := (memory.Answer{Silent: []string{"Quiet"}}).Text(8000); got != "" {
		t.Errorf("an empty answer says %q", got)
	}
}

func TestReplayKeepsTheLatestValueInTheFirstOrder(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	write := func(id int64, fields ...memory.Field) memory.Entry {
		return memory.Entry{ID: id, AuthorID: "d", Project: "webapp", List: "launch", Fields: fields, WrittenAt: at.Add(time.Duration(id) * time.Hour)}
	}
	got := memory.Replay([]memory.Entry{
		write(1, memory.Field{Name: "zone", Value: "eu"}, memory.Field{Name: "area", Value: 1.0}),
		write(2, memory.Field{Name: "task", Value: "ship"}, memory.Field{Name: "status", Value: "doing"}, memory.Field{Name: "by", Value: "d"}),
		write(3, memory.Field{Name: "area", Value: nil}, memory.Field{Name: "zone", Value: "us"}, memory.Field{Name: "never", Value: nil}),
		write(4, memory.Field{Name: "task", Value: "ship"}, memory.Field{Name: "status", Value: "done"}),
	})
	want := []*memory.List{{
		AuthorID: "d", Project: "webapp", Name: "launch", WrittenAt: at.Add(4 * time.Hour), StateAt: at.Add(3 * time.Hour),
		State: memory.Fields{{Name: "zone", Value: "us"}},
		Tasks: []*memory.Task{{
			Name: "ship", LastEntry: 4, WrittenAt: at.Add(4 * time.Hour),
			Details: memory.Fields{{Name: "status", Value: "done"}, {Name: "by", Value: "d"}},
		}},
	}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("lists (-want +got):\n%s", diff)
	}
	if got[0].Tasks[0].Open() {
		t.Error("a task that is done is still open")
	}
}
