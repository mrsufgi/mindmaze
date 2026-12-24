package memory

import (
	"fmt"
	"strings"
	"time"
)

const footer = "A name is whose session wrote the note. Most notes are what their agent found, not their opinion."

// Answer is what a search found, best note first.
type Answer struct {
	Notes  []Note
	Silent []string
}

// Text shows the notes under their authors' names in at most room UTF-16 units. More notes get less room each, so
// none is cut off.
func (a Answer) Text(room int) string {
	if len(a.Notes) == 0 {
		return ""
	}
	closing := footer
	if len(a.Silent) > 0 {
		closing = "No close match: " + strings.Join(a.Silent, ", ") + ".\n\n" + footer
	}
	room -= units(closing)
	var authors []string
	byAuthor := map[string][]*Note{}
	for i := range a.Notes {
		note := &a.Notes[i]
		if byAuthor[note.AuthorID] == nil {
			authors = append(authors, note.AuthorID)
			room -= units(note.Author) + len(":\n\n")
		}
		byAuthor[note.AuthorID] = append(byAuthor[note.AuthorID], note)
	}
	var text strings.Builder
	for _, author := range authors {
		text.WriteString(byAuthor[author][0].Author + ":\n")
		for _, note := range byAuthor[author] {
			text.WriteString(note.show(room/len(a.Notes)) + "\n")
		}
		text.WriteString("\n")
	}
	return text.String() + closing
}

// show fits the note and the line break after it in room.
func (n *Note) show(room int) string {
	start := fmt.Sprintf("#%s %s [%s] ", n.ID, day(n.WrittenAt), oneLine(n.Type, 20))
	end := " · " + oneLine(n.Project, 50)
	head := start + oneLine(n.Title, min(200, room-units(start)-units(end)-1)) + end
	left := min(500, room-units(head)-len("\n  \n"))
	if left < 40 || n.Narrative == "" {
		return head
	}
	return head + "\n  " + oneLine(n.Narrative, left)
}

// Brief lists notes one per line for the start of a session, in at most room UTF-16 units.
func Brief(notes []Note, room int) string {
	lines := make([]string, 0, len(notes))
	for i := range notes {
		note := &notes[i]
		lines = append(lines,
			fmt.Sprintf("- %s, %s: [%s] %s", note.Author, day(note.WrittenAt), oneLine(note.Type, 20), oneLine(note.Title, 160)))
	}
	return clip(strings.Join(lines, "\n"), room)
}

func day(t time.Time) string { return t.UTC().Format(time.DateOnly) }
