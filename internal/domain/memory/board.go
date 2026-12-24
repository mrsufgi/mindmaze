package memory

import (
	"slices"
	"time"
)

// Field is a named value of a list or a task.
type Field struct {
	Name  string
	Value any
}

// Fields keeps the order in which the fields were first written.
type Fields []Field

// Get returns the value of a field, or nil.
func (f Fields) Get(name string) any {
	for _, field := range f {
		if field.Name == name {
			return field.Value
		}
	}
	return nil
}

func (f *Fields) apply(changes Fields) {
	for _, change := range changes {
		at := slices.IndexFunc(*f, func(field Field) bool { return field.Name == change.Name })
		switch {
		case change.Value == nil && at >= 0:
			*f = slices.Delete(*f, at, at+1)
		case change.Value == nil:
		case at >= 0:
			(*f)[at].Value = change.Value
		default:
			*f = append(*f, change)
		}
	}
}

// Entry is one shared write to a work list.
type Entry struct {
	ID        int64
	AuthorID  string
	Author    string
	Project   string
	List      string
	Fields    Fields
	WrittenAt time.Time
}

// List is a member's work list as it stands after every write to it.
type List struct {
	AuthorID  string
	Author    string
	Project   string
	Name      string
	State     Fields
	Tasks     []*Task
	WrittenAt time.Time
	// StateAt is zero when nothing but tasks was written.
	StateAt time.Time
}

// Task is an item of a list.
type Task struct {
	Name      string
	Details   Fields
	LastEntry int64
	WrittenAt time.Time
}

// TaskStatus is the field that says how far a task or a list is.
const TaskStatus = "status"

// Status is empty when the task has none.
func (t *Task) Status() string {
	status, _ := t.Details.Get(TaskStatus).(string)
	return status
}

// Open reports whether the task still waits for someone.
func (t *Task) Open() bool { return t.Status() != "done" && t.Status() != "dropped" }

// Replay applies the entries in order: the latest value of a field wins and nil clears it.
func Replay(entries []Entry) []*List {
	type key struct{ author, project, name string }
	var lists []*List
	byKey := map[key]*List{}
	for _, entry := range entries {
		at := key{entry.AuthorID, entry.Project, entry.List}
		list, ok := byKey[at]
		if !ok {
			list = &List{AuthorID: entry.AuthorID, Author: entry.Author, Project: entry.Project, Name: entry.List}
			byKey[at] = list
			lists = append(lists, list)
		}
		list.write(entry)
	}
	return lists
}

func (l *List) write(entry Entry) {
	l.WrittenAt = entry.WrittenAt
	values := slices.DeleteFunc(slices.Clone(entry.Fields), func(field Field) bool { return field.Name == "task" })
	name, ok := entry.Fields.Get("task").(string)
	if !ok {
		l.StateAt = entry.WrittenAt
		l.State.apply(values)
		return
	}
	at := slices.IndexFunc(l.Tasks, func(task *Task) bool { return task.Name == name })
	if at < 0 {
		at = len(l.Tasks)
		l.Tasks = append(l.Tasks, &Task{Name: name})
	}
	task := l.Tasks[at]
	task.LastEntry, task.WrittenAt = entry.ID, entry.WrittenAt
	task.Details.apply(values)
}
