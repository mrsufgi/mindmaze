package memory

import (
	"slices"
	"strings"
	"unicode/utf8"
)

// maxQuestion is how much of a question is read, in UTF-16 units.
const maxQuestion = 500

// Question is what a teammate asks the memory.
type Question struct {
	// Topic is the words to look for. Names of members are left out.
	Topic string
	// named holds the members the question names. Their notes are the only ones searched.
	named   []Member
	members []Member
}

// ParseQuestion finds the members a question names and the words it is about.
func ParseQuestion(text string, members []Member) Question {
	// Postgres refuses a NUL and reads <Suspense> as an HTML tag, which it drops.
	asked := strings.NewReplacer("<", " ", ">", " ", "\x00", " ").Replace(clip(text, maxQuestion))
	question := Question{members: members}
	words := wordsIn(asked)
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
	for part := range strings.FieldsSeq(asked) {
		if slices.ContainsFunc(wordsIn(part), func(word string) bool {
			return utf8.RuneCountInString(word) > 1 && !slices.Contains(names, word)
		}) {
			topic = append(topic, part)
		}
	}
	question.Topic = strings.Join(topic, " ")
	return question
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
