// Package memory is what a team shares: notes, who wrote them, who may see them, and how an answer reads.
package memory

import (
	"errors"
	"slices"
	"strings"
	"time"
)

var (
	// ErrNotMember means the member is outside the team.
	ErrNotMember = errors.New("not a member")
	// ErrUnauthorized means the token and the member do not belong together.
	ErrUnauthorized = errors.New("unauthorized")
	// ErrNotFound means there is no such note, or the asker may not know of it.
	ErrNotFound = errors.New("not found")
	// ErrInvite means an invite was used, replaced or expired.
	ErrInvite = errors.New("invite is not valid")
	// ErrNotSharing means a member shares no project.
	ErrNotSharing = errors.New("member shares nothing")
	// ErrGap means a page starts after the last change that was saved.
	ErrGap = errors.New("page starts after the last saved change")
)

// AllProjects in place of a project key shares every project, also those to come.
const AllProjects = "*"

// Team is the group that shares one memory.
type Team struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Member is a person in the team.
type Member struct {
	ID     string
	Name   string
	Role   string
	Teams  []Team
	Shares bool
}

// Note is a shared note as a teammate reads it.
type Note struct {
	ID        string
	AuthorID  string
	Author    string
	Project   string
	Type      string
	Title     string
	Narrative string
	WrittenAt time.Time
}

// Scope is a project one author shares notes of.
type Scope struct {
	AuthorID string
	Author   string
	Project  string
}

// Draft is a note as its author's client sends it. DocID is the client's own name for it.
type Draft struct {
	DocID      string
	SessionID  string
	Project    string
	MergedInto string
	Type       string
	Title      string
	Subtitle   string
	Narrative  string
	Facts      []string
	// Files are the paths the author's session read or changed for the note.
	Files []string
	// Pictures are the ids of what the author's session looked at. Each arrives on its own, before the note or after it.
	Pictures  []string
	Words     string
	WrittenAt time.Time
}

// Picture is what an author's session looked at, such as a screenshot.
type Picture struct {
	ID      string
	OwnerID string
	// Recipe and Encoder say how the client made WebP. It wants them back.
	Recipe  string
	Encoder string
	Width   int
	Height  int
	WebP    []byte
}

// EntryDraft is one write to a work list as its author's client sends it.
type EntryDraft struct {
	DocID     string
	Project   string
	List      string
	Fields    map[string]any
	WrittenAt time.Time
}

// Move gives the notes of a session, of a project or of both another project.
type Move struct {
	From MoveFrom
	To   MoveTo
}

// MoveFrom picks notes. An empty field matches every note.
type MoveFrom struct {
	SessionID   string
	Project     string
	NotMergedIn bool
}

// MoveTo is what the notes get. An empty field changes nothing.
type MoveTo struct {
	Project    string
	MergedInto string
}

// Change is one step in the log of what a member wrote. At most one field is set.
type Change struct {
	Seq         int64
	SaveNote    *Draft
	DeleteNote  string
	SaveEntry   *EntryDraft
	DeleteEntry string
	Move        *Move
}

// Page is a run of a member's changes. A new epoch means the log starts over.
type Page struct {
	MemberID string
	Epoch    string
	After    int64
	Through  int64
	Changes  []Change
}

// maxWords is what one note adds to the word index, in units. Postgres takes no more than 1 MB of text.
const maxWords = 200_000

// SearchWords is the text a note is found by.
func SearchWords(parts ...string) string {
	return clip(strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), "\n"), maxWords)
}

// ProjectKey is what makes two project names the same one: a worktree named app/fix-login belongs to app.
func ProjectKey(name string) string {
	project, _, _ := strings.Cut(name, "/")
	return strings.ToLower(strings.TrimSpace(project))
}

// CleanFiles normalizes paths and removes duplicates.
func CleanFiles(files []string) []string {
	for i, file := range files {
		files[i] = strings.ReplaceAll(file, `\`, "/")
	}
	slices.Sort(files)
	return slices.Compact(files)
}
