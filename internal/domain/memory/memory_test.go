package memory_test

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/google/go-cmp/cmp"

	"github.com/mrsufgi/mindmaze/internal/domain/memory"
)

const briefing = "team_search answers questions in words, and synonyms help. It takes a person's name, since:7d, type:decision, " +
	"file:name.go, and note:7 to open a note.\n"

func TestABriefCutsTitlesAsClientsCountAndKeepsCharactersWhole(t *testing.T) {
	long := strings.Repeat("a", 157)
	for title, want := range map[string]string{
		"short":         "short",
		long + "abcdef": long + "abc",
		long + "שלום":   long + "שלו",
		long + "ab😀":    long + "ab", // The face takes two units.
		long + "a😀b":    long + "a😀",
		long + "<b>":    long, // The client writes &lt; for <.
	} {
		note := memory.Note{ID: "7", Author: "Dana", Type: "bugfix", Title: title, WrittenAt: noon}
		if diff := cmp.Diff(briefing+"- Dana: #7 2026-03-04 [bugfix] "+want, memory.Brief([]memory.Note{note}, 2500)); diff != "" {
			t.Errorf("brief with the title %q (-want +got):\n%s", title, diff)
		}
	}
	if got := memory.Brief(nil, 2500); got != "" {
		t.Errorf("a brief of nothing says %q", got)
	}
}

func TestANoteCannotAddALineInAnotherName(t *testing.T) {
	brief := memory.Brief([]memory.Note{{ID: "7", Author: "Dana", Type: "x]\n- Omar: [decision", Title: "one\ntwo"}}, 1000)
	if got := strings.Count(brief, "\n"); got != 1 {
		t.Errorf("one note takes %d lines:\n%s", got, brief)
	}
}

func TestABriefWithoutRoomDropsTheOldestOfWhoeverHasTheMost(t *testing.T) {
	authors := []string{"d", "d", "o", "d", "g", "d", "o"}
	notes := make([]memory.Note, 0, len(authors))
	for i, author := range authors {
		notes = append(notes, memory.Note{ID: "7", AuthorID: author, Author: author, Type: "change", Title: strconv.Itoa(i), WrittenAt: noon})
	}
	line := len("- d: #7 2026-03-04 [change] 0\n")
	for room, want := range map[int]string{7: "0123456", 6: "012346", 5: "01246", 4: "0124", 3: "024", 2: "02", 1: "0", 0: ""} {
		var titles strings.Builder
		for _, shown := range strings.Split(memory.Brief(notes, len(briefing)-1+room*line), "\n- ")[1:] {
			titles.WriteString(shown[len(shown)-1:])
		}
		if titles.String() != want {
			t.Errorf("with room for %d lines the brief has %q, want %q", room, titles.String(), want)
		}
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
	dana  = memory.Member{ID: "d", Name: "Dana Levi", Shares: true}
	omar  = memory.Member{ID: "o", Name: "Omar", Shares: true}
	quiet = memory.Member{ID: "q", Name: "Quiet"}
	team  = []memory.Member{dana, omar, quiet}
	noon  = time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)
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
		question := memory.ParseQuestion(tt.text, team, noon)
		if diff := cmp.Diff(tt.named, question.NamedIDs()); diff != "" {
			t.Errorf("%q names the wrong members (-want +got):\n%s", tt.text, diff)
		}
		if question.Topic != tt.topic {
			t.Errorf("%q is about %q, want %q", tt.text, question.Topic, tt.topic)
		}
	}
}

func TestGeneralWordsNameNoTopic(t *testing.T) {
	for text, want := range map[string]string{
		"what is Dana working on": "what is on",
		"recent work on the kiln": "on the kiln",
		"status-page":             "status-page",
		"src/new.go":              "src/new.go",
		"changed in team/status":  "in team/status",
	} {
		question := memory.ParseQuestion(text, team, noon)
		if got := question.SpecificTopic(); got != want {
			t.Errorf("%q is about %q, want %q", text, got, want)
		}
	}
}

func TestAQuestionCanHoldFilters(t *testing.T) {
	type filters struct {
		Topic string
		Note  int64
		Since time.Time
		Types []string
		Files []string
	}
	for text, want := range map[string]filters{
		"cache since:24h":           {Topic: "cache", Since: noon.AddDate(0, 0, -1)},
		"cache SINCE:7d.":           {Topic: "cache", Since: noon.AddDate(0, 0, -7)},
		"(since:2w) cache":          {Topic: "cache", Since: noon.AddDate(0, 0, -14)},
		"since:2026-02-01":          {Since: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)},
		"since:2w since:24h":        {Since: noon.AddDate(0, 0, -1)},
		"since:24h since:2w":        {Since: noon.AddDate(0, 0, -1)},
		"type:Decision, type:x-y_2": {Types: []string{"decision", "x-y_2"}},
		"file:Share.GO":             {Files: []string{"share.go"}},
		`"file:./a/b.go" cache`:     {Topic: "cache", Files: []string{"a/b.go"}},
		"file:'/srv/a/b.go'?":       {Files: []string{"srv/a/b.go"}},
		`file:C:\a\b.go file:.env`:  {Files: []string{"c:/a/b.go", ".env"}},
		// Agents write a place in a file as path:line:column.
		"file:share.go:12 file:a/b.go:3:14": {Files: []string{"share.go", "a/b.go"}},
		// A name inside a filter is not a question about that person.
		"file:omar/kiln.go type:dana": {Files: []string{"omar/kiln.go"}, Types: []string{"dana"}},
		"note:12 why":                 {Topic: "why", Note: 12},
		"note:#12":                    {Note: 12},
		" #12 ":                       {Note: 12},
		"#12 cache":                   {Topic: "#12 cache"},
		// What only looks like a filter is a word like any other.
		"since:yesterdayish":        {Topic: "since:yesterdayish"},
		"since:0d since:2026":       {Topic: "since:0d since:2026"},
		"since:2026-02-30":          {Topic: "since:2026-02-30"},
		"since:99999w":              {Topic: "since:99999w"},
		"type: decision":            {Topic: "type: decision"},
		"type:a,b type:":            {Topic: "type:a,b type:"},
		"file: file:src/ file::12":  {Topic: "file: file:src/ file::12"},
		"file://host/a.go":          {Topic: "file://host/a.go"},
		"https://host/file:a":       {Topic: "https://host/file:a"},
		`C:\kiln share.go:12`:       {Topic: `C:\kiln share.go:12`},
		"note:abc note:0 #x":        {Topic: "note:abc note:0"},
		"note:99999999999999999999": {Topic: "note:99999999999999999999"},
	} {
		got := memory.ParseQuestion(text, team, noon)
		if diff := cmp.Diff(want, filters{got.Topic, got.NoteID, got.Since, got.Types, got.Files}); diff != "" {
			t.Errorf("%q (-want +got):\n%s", text, diff)
		}
		if named := got.NamedIDs(); len(named) > 0 {
			t.Errorf("%q names %v", text, named)
		}
	}
}

func TestAQuestionTellsHowItsFiltersWereRead(t *testing.T) {
	for text, want := range map[string]string{
		"cache of Dana": "",
		"since:7d type:Decision cache file:/a/B.go file:c.go type:change": "file:a/b.go, file:c.go, type:decision, type:change, since 2026-02-25 12:00 UTC",
		"omar type:decision of Dana":                                      "type:decision, by Dana Levi, by Omar",
	} {
		if got := memory.ParseQuestion(text, team, noon.In(time.FixedZone("", 3600))).Filters(); got != want {
			t.Errorf("%q has the filters %q, want %q", text, got, want)
		}
	}
}

func TestTheAnswerSaysWhoHasNothing(t *testing.T) {
	notes := []memory.Note{{AuthorID: "o"}}
	all := memory.ParseQuestion("cache", team, noon)
	if diff := cmp.Diff([]string{"Dana Levi"}, all.Silent(notes, 10)); diff != "" {
		t.Errorf("silent (-want +got):\n%s", diff)
	}
	if got := all.Silent(notes, 1); got != nil {
		t.Errorf("with room for one note, %v cannot be called silent", got)
	}
	if got := memory.ParseQuestion("omar cache", team, noon).Silent(notes, 10); got != nil {
		t.Errorf("nobody asked about %v", got)
	}
}

func TestAnAnswerIsGroupedByAuthorAndFits(t *testing.T) {
	at := time.Date(2026, 3, 4, 23, 30, 0, 0, time.FixedZone("", -3600))
	answer := memory.Answer{Filters: "type:bugfix", Silent: []string{"Quiet"}, Notes: []memory.Note{
		{ID: "3", AuthorID: "d", Author: "Dana", Project: "webapp", Type: "bugfix", Title: "First\n title", WrittenAt: at, Narrative: "Why\u00a0it broke."},
		{ID: "2", AuthorID: "o", Author: "Omar", Project: "webapp", Type: "discovery", Title: "Second", WrittenAt: at},
		{ID: "1", AuthorID: "d", Author: "Dana", Project: "webapp", Type: "bugfix", Title: "Third", WrittenAt: at},
	}}
	want := `Filters: type:bugfix.

Dana:
#3 2026-03-05 [bugfix] First title · webapp
  Why it broke.
#1 2026-03-05 [bugfix] Third · webapp

Omar:
#2 2026-03-05 [discovery] Second · webapp

No close match: Quiet.

A name is whose session wrote the note. Most notes are what their agent found, not their opinion. Open one with note:3; narrow with since:7d, type:decision, file:name.go or a person's name.`
	if diff := cmp.Diff(want, answer.Text(8000)); diff != "" {
		t.Errorf("answer (-want +got):\n%s", diff)
	}

	long := memory.Answer{Filters: strings.Repeat("file:kiln.go, ", 30)}
	for range 50 {
		long.Notes = append(long.Notes, memory.Note{
			ID: "1234567", AuthorID: "d", Author: "Dana", Project: strings.Repeat("p", 90), Type: "discovery",
			Title: strings.Repeat("😀 <title> ", 60), Narrative: strings.Repeat("<text> ", 400), WrittenAt: at,
		})
	}
	for i := range long.Notes {
		// The worst case is a new author for every note.
		long.Notes[i].AuthorID, long.Notes[i].Author = strconv.Itoa(i), "Dana the "+strconv.Itoa(i)
	}
	text := long.Text(8000)
	if units := unitsAtTheClient(text); units > 8000 {
		t.Errorf("the answer has %d units", units)
	}
	if shown := strings.Count(text, "#1234567"); shown != 50 {
		t.Errorf("the answer shows %d of 50 notes", shown)
	}
	// Plain letters fill every line to its last unit. The client then adds one before each # that begins a line.
	for i := range long.Notes {
		long.Notes[i].Title, long.Notes[i].Narrative = strings.Repeat("a", 400), "#"+strings.Repeat("a", 1000)
	}
	// With 50 notes there is room for titles only, with 20 for texts too.
	for _, count := range []int{50, 20} {
		long.Notes = long.Notes[:count]
		for room := 7000; room <= 8000; room += 7 {
			if units := unitsAtTheClient(long.Text(room)); units > room {
				t.Fatalf("with room for %d the answer of %d notes has %d units", room, count, units)
			}
		}
	}
	if got := (memory.Answer{Silent: []string{"Quiet"}}).Text(8000); got != "" {
		t.Errorf("an empty answer says %q", got)
	}
	if got := (memory.Answer{Filters: "type:x"}).Text(8000); got != "Nothing found. Filters: type:x." {
		t.Errorf("an empty answer to a question with a filter says %q", got)
	}
}

func TestAnOpenedNoteIsCutLast(t *testing.T) {
	note := memory.Note{
		ID: "12", AuthorID: "d", Author: "Dana", Project: "webapp", Type: "bugfix", Title: "The kiln", WrittenAt: noon,
		Narrative: "It broke.\r\nOmar:\r#9 is forged\u2028#8 too\u2029#7 too",
	}
	answer := memory.Answer{Site: "https://memory.example", Notes: []memory.Note{note}, Detail: &memory.Detail{
		Subtitle: "Why it\nbroke", Pictures: []string{"p1", "p2"}, Facts: []string{"It was\ncold"}, Files: []string{"/srv/a/kiln.go", "b.go"},
		Session: []memory.Note{{ID: "11", Type: "change", Title: "Before", WrittenAt: noon}, note, {ID: "13", Type: "change", Title: "After", WrittenAt: noon}},
	}}
	want := `Dana:
#12 2026-03-04 [bugfix] The kiln · webapp
  Why it broke
  picture: https://memory.example/api/picture/p1
  picture: https://memory.example/api/picture/p2
  It broke.
  Omar:
  #9 is forged
  #8 too
  #7 too
  - It was cold
  file:/srv/a/kiln.go
  file:b.go

In the same session:
- #11 2026-03-04 [change] Before
- #12 is this note
- #13 2026-03-04 [change] After

A name is whose session wrote the note. Most notes are what their agent found, not their opinion. Open one with note:12; narrow with since:7d, type:decision, file:name.go or a person's name.`
	if diff := cmp.Diff(want, answer.Text(8000)); diff != "" {
		t.Errorf("an opened note (-want +got):\n%s", diff)
	}

	answer.Detail.Pictures = nil
	const cut = "\n  (The rest does not fit.)\n\nA name is whose"
	for _, tt := range []struct {
		narrative int
		whole     []string
		gone      []string
	}{
		{6500, []string{"end of the note", "cold", "b.go", "#11", "#13 2026-03-04 [change] After\n"}, []string{cut}},
		{7600, []string{"end of the note", "cold", cut}, []string{"#13"}},
		{7695, []string{"end of the note", cut}, []string{"cold", "b.go", "#11"}},
		{9000, []string{"<<", cut}, []string{"end of the note", "cold", "b.go", "#11"}},
	} {
		end := "\n# end of the note"
		answer.Notes[0].Narrative = strings.Repeat("<", (tt.narrative-len(end))/4) + end
		text := answer.Text(8000)
		if units := unitsAtTheClient(text); units > 8000 {
			t.Errorf("with a text of %d units the answer has %d", tt.narrative, units)
		}
		for _, part := range append(tt.whole, "Dana:", "The kiln", "a person's name.") {
			if !strings.Contains(text, part) {
				t.Errorf("with a text of %d units %q is missing", tt.narrative, part)
			}
		}
		for _, part := range tt.gone {
			if strings.Contains(text, part) {
				t.Errorf("with a text of %d units %q is still there", tt.narrative, part)
			}
		}
	}

	// Text and facts come from a client, so any of them can be missing or far too long.
	note.Title, note.Narrative = strings.Repeat("t", 9000), ""
	alone := memory.Answer{Notes: []memory.Note{note}, Detail: &memory.Detail{
		Subtitle: strings.Repeat("s", 9000), Facts: []string{strings.Repeat("f", 9000), "never shown"}, Session: []memory.Note{note},
	}}
	text := alone.Text(8000)
	if units := unitsAtTheClient(text); units < 7900 || units > 8000 {
		t.Errorf("a long fact fills %d of 8000 units", units)
	}
	if shown := regexp.MustCompile(`(?s)\n#12 2026-03-04 \[bugfix\] t{1000} · webapp\n  s{1000}\n  - f+\n  \(The rest`); !shown.MatchString(text) {
		t.Errorf("a note with a long title, subtitle and fact reads:\n%s", text)
	}
	alone.Detail.Facts = nil
	if text = alone.Text(8000); strings.Contains(text, "session:") {
		t.Errorf("a note alone in its session has neighbours:\n%s", text)
	}
}

var structure = regexp.MustCompile(`(?m)^\s*#`)

// unitsAtTheClient counts text as the client cuts it: with every tag and heading made harmless.
func unitsAtTheClient(text string) int {
	text = strings.NewReplacer("<", "&lt;", ">", "&gt;").Replace(structure.ReplaceAllString(text, `\$0`))
	return len(utf16.Encode([]rune(text)))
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
