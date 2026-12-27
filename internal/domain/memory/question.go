package memory

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// maxQuestion is how much of a question is read, in UTF-16 units.
const maxQuestion = 500

// Question is what a teammate asks the memory.
type Question struct {
	// Topic is the words to look for. Names of members are left out.
	Topic string
	// NoteID is the note to open. The rest of the question does not matter then.
	NoteID int64
	// Since, Types and Files are filters. An empty one matches every note, and one of several types or files is enough.
	Since time.Time
	Types []string
	Files []string
	// named holds the members the question names. Their notes are the only ones searched.
	named   []Member
	members []Member
}

// ParseQuestion finds the members a question names, its filters and the words it is about.
func ParseQuestion(text string, members []Member, now time.Time) Question {
	// Postgres refuses a NUL and reads <Suspense> as an HTML tag, which it drops.
	asked := clip(strings.NewReplacer("<", " ", ">", " ", "\x00", " ").Replace(text), maxQuestion)
	question := Question{members: members}
	if id, only := strings.CutPrefix(strings.TrimSpace(asked), "#"); only && question.readFilter("note:"+id, now) {
		return question
	}
	// A filter such as file:dana/kiln.go names nobody, so the filters go first.
	parts := slices.DeleteFunc(strings.Fields(asked), func(part string) bool { return question.readFilter(part, now) })
	words := wordsIn(strings.Join(parts, " "))
	var names []string
	for _, member := range members {
		// People ask about Dana, not about Dana Levi.
		if name := wordsIn(member.Name); len(name) > 0 && slices.Contains(words, name[0]) {
			question.named = append(question.named, member)
			names = append(names, name...)
		}
	}
	// Postgres stores a file name or a path as one word, so its parts stay together.
	var topic []string
	for _, part := range parts {
		if slices.ContainsFunc(wordsIn(part), func(word string) bool {
			return utf8.RuneCountInString(word) > 1 && !slices.Contains(names, word)
		}) {
			topic = append(topic, part)
		}
	}
	question.Topic = strings.Join(topic, " ")
	return question
}

// generalWords name no topic by themselves: "what is Dana working on" asks for the latest work.
var generalWords = map[string]bool{
	"work": true, "works": true, "working": true, "latest": true, "recent": true, "recently": true,
	"lately": true, "new": true, "now": true, "current": true, "currently": true, "today": true,
	"week": true, "update": true, "updates": true, "status": true, "progress": true, "changed": true,
	"happened": true, "everyone": true, "team": true, "thinking": true,
}

// SpecificTopic is the topic without general words. A path such as team/status is not one of them.
func (q Question) SpecificTopic() string {
	parts := slices.DeleteFunc(strings.Fields(q.Topic), func(part string) bool {
		words := wordsIn(part)
		return len(words) == 1 && generalWords[words[0]]
	})
	return strings.Join(parts, " ")
}

var (
	age         = regexp.MustCompile(`^([1-9]\d{0,3})([hdw])$`)
	hours       = map[string]int{"h": 1, "d": 24, "w": 7 * 24}
	noteType    = regexp.MustCompile(`^[a-z0-9_-]+$`)
	placeInFile = regexp.MustCompile(`(:\d+)+$`)
)

// readFilter keeps a word such as since:7d and tells whether it is one. A word that only looks like a filter is left to
// be searched for.
func (q *Question) readFilter(word string, now time.Time) bool {
	const quotes = "\"'`"
	word = strings.TrimRight(strings.TrimLeft(word, "(["+quotes), ".,;:?!)]"+quotes)
	name, value, _ := strings.Cut(strings.ToLower(word), ":")
	value = strings.Trim(value, quotes)
	switch name {
	case "note":
		id, err := strconv.ParseInt(strings.TrimPrefix(value, "#"), 10, 64)
		if err != nil || id < 1 {
			return false
		}
		q.NoteID = id
	case "since":
		since, err := time.Parse(time.DateOnly, value)
		if ago := age.FindStringSubmatch(value); ago != nil {
			count, _ := strconv.Atoi(ago[1])
			since, err = now.Add(-time.Duration(count*hours[ago[2]])*time.Hour), nil
		}
		if err != nil {
			return false
		}
		if since.After(q.Since) {
			q.Since = since
		}
	case "type":
		if !noteType.MatchString(value) {
			return false
		}
		q.Types = append(q.Types, value)
	case "file":
		file := strings.ReplaceAll(placeInFile.ReplaceAllString(value, ""), `\`, "/")
		// What follows two slashes is a URL, and a folder is no file.
		if file == "" || strings.HasPrefix(file, "//") || strings.HasSuffix(file, "/") {
			return false
		}
		q.Files = append(q.Files, strings.TrimPrefix(strings.TrimPrefix(file, "./"), "/"))
	default:
		return false
	}
	return true
}

// Filters tells how the filters were read, so that whoever asked sees one that was read wrong. A named member is among
// them, as an empty answer is only about their notes.
func (q Question) Filters() string {
	var read []string
	for _, file := range q.Files {
		read = append(read, "file:"+file)
	}
	for _, name := range q.Types {
		read = append(read, "type:"+name)
	}
	if !q.Since.IsZero() {
		read = append(read, "since "+q.Since.UTC().Format("2006-01-02 15:04 UTC"))
	}
	if len(read) > 0 {
		for _, member := range q.named {
			read = append(read, "by "+member.Name)
		}
	}
	return strings.Join(read, ", ")
}

// NamedIDs is never nil: an empty list means that nobody is named.
func (q Question) NamedIDs() []string {
	ids := make([]string, 0, len(q.named))
	for _, member := range q.named {
		ids = append(ids, member.ID)
	}
	return ids
}

// Silent names the members who share notes and have none in the answer.
func (q Question) Silent(notes []Note, limit int) []string {
	asked := q.members
	if len(q.named) > 0 {
		asked = q.named
	}
	asked = slices.DeleteFunc(slices.Clone(asked), func(member Member) bool { return !member.Shares })
	// With fewer notes than people, a missing name can also mean there was no room.
	if limit < len(asked) {
		return nil
	}
	answered := map[string]bool{}
	for i := range notes {
		answered[notes[i].AuthorID] = true
	}
	var silent []string
	for _, member := range asked {
		if !answered[member.ID] {
			silent = append(silent, member.Name)
		}
	}
	return silent
}
