package memory

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// footer teaches with the id of a note in the answer: the client would show <id> as &lt;id&gt;.
func footer(id string) string {
	return "A name is whose session wrote the note. Most notes are what their agent found, not their opinion. " +
		"Open one with note:" + id + "; narrow with since:7d, type:decision, file:name.go or a person's name."
}

// escape is what the client puts before a line that begins like a heading.
const escape = `\`

// PicturePath comes before the id of a picture in its link.
const PicturePath = "/api/picture/"

// Answer is what a search found, best note first.
type Answer struct {
	// Site is the address that links begin with.
	Site string
	// Filters is how the filters of the question were read.
	Filters string
	Notes   []Note
	Silent  []string
	// Detail is set when a question opens a note, which is then the only one in Notes.
	Detail *Detail
}

// Detail is what only an opened note shows.
type Detail struct {
	Subtitle string
	Facts    []string
	Files    []string
	// Pictures are the ids of those that arrived.
	Pictures []string
	// Session is the note among those its author's session wrote just before and after it.
	Session []Note
}

// Text shows the notes under their authors' names in at most room UTF-16 units. More notes get less room each, so
// none is cut off.
func (a Answer) Text(room int) string {
	switch {
	case len(a.Notes) == 0 && a.Filters == "":
		return ""
	case len(a.Notes) == 0:
		return "Nothing found. Filters: " + a.Filters + "."
	case a.Detail != nil:
		return a.whole(room)
	}
	var opening string
	if a.Filters != "" {
		opening = "Filters: " + a.Filters + ".\n\n"
	}
	closing := footer(a.Notes[0].ID)
	if len(a.Silent) > 0 {
		closing = "No close match: " + strings.Join(a.Silent, ", ") + ".\n\n" + closing
	}
	room -= units(opening) + units(closing)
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
	return opening + text.String() + closing
}

// breaks are what the client takes for the end of a line.
var breaks = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u2028", "\n", "\u2029", "\n")

// whole shows an opened note. What does not fit is cut from the end, so its own text goes last.
func (a Answer) whole(room int) string {
	const rest = "  (The rest does not fit.)\n"
	note, closing := &a.Notes[0], "\n"+footer(a.Notes[0].ID)
	room -= units(rest + closing)
	var text strings.Builder
	write := func(line string) {
		if shown := clip(line, room-len(escape+"\n")); shown != "" {
			text.WriteString(shown + "\n")
		}
		room -= units(line + escape + "\n")
	}
	write(note.Author + ":")
	write(note.label() + oneLine(note.Title, 1000) + " · " + oneLine(note.Project, 50))
	if a.Detail.Subtitle != "" {
		write("  " + oneLine(a.Detail.Subtitle, 1000))
	}
	for _, id := range a.Detail.Pictures {
		write("  picture: " + a.Site + PicturePath + id)
	}
	if note.Narrative != "" {
		// Every line is set in, as a note could hold one that passes for another note.
		for line := range strings.SplitSeq(breaks.Replace(note.Narrative), "\n") {
			write("  " + line)
		}
	}
	for _, fact := range a.Detail.Facts {
		write("  - " + flat(fact))
	}
	for _, file := range a.Detail.Files {
		write("  file:" + flat(file))
	}
	if len(a.Detail.Session) > 1 {
		write("\nIn the same session:")
		for i := range a.Detail.Session {
			if around := &a.Detail.Session[i]; around.ID == note.ID {
				write("- #" + note.ID + " is this note")
			} else {
				write("- " + around.label() + oneLine(around.Title, 200))
			}
		}
	}
	if room < 0 {
		text.WriteString(rest)
	}
	return text.String() + closing
}

// label is how a note begins in every list.
func (n *Note) label() string {
	return fmt.Sprintf("#%s %s [%s] ", n.ID, n.WrittenAt.UTC().Format(time.DateOnly), oneLine(n.Type, 20))
}

// show fits the note and the line break after it in room.
func (n *Note) show(room int) string {
	start := n.label()
	end := " · " + oneLine(n.Project, 50)
	head := start + oneLine(n.Title, min(200, room-units(start)-units(end)-len(escape+"\n"))) + end
	left := min(500, room-units(head)-len(escape+"\n"+escape+"  \n"))
	if left < 40 || n.Narrative == "" {
		return head
	}
	return head + "\n  " + oneLine(n.Narrative, left)
}

// Brief lists notes one per line for the start of a session, in at most room units. When they do not fit, the oldest
// note of whoever has the most gives way, so that everyone keeps a place.
func Brief(notes []Note, room int) string {
	for len(notes) > 0 {
		var text strings.Builder
		text.WriteString("team_search answers questions in words, and synonyms help. It takes a person's name, since:7d, type:decision, " +
			"file:name.go, and note:" + notes[0].ID + " to open a note.")
		lines := map[string]int{}
		for i := range notes {
			note := &notes[i]
			text.WriteString("\n- " + note.Author + ": " + note.label() + oneLine(note.Title, 160))
			lines[note.AuthorID]++
		}
		if units(text.String()) <= room {
			return text.String()
		}
		most := slices.Max(slices.Collect(maps.Values(lines)))
		oldest := len(notes) - 1
		for lines[notes[oldest].AuthorID] < most {
			oldest--
		}
		notes = slices.Delete(slices.Clone(notes), oldest, oldest+1)
	}
	return ""
}
