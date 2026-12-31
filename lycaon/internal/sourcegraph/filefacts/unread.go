package filefacts

import (
	"errors"
	"iter"
	"maps"
	"slices"
	"strings"
	"unicode"
)

// ErrUnread ends an answer that needs files without stored facts. The Unread of
// its reader says which.
var ErrUnread = errors.New("the answer needs files that are not read yet")

// Unread are the files of a question that have no current facts, and which of
// them the answer needs. A project that is read for the first time has many,
// and a question about a part of it can be answered before all are read.
type Unread struct {
	// Total is how many files the question was asked over.
	Total int
	left  map[string]bool
	paths map[string]bool
	names map[nameWant][]string
	// settled are the names that no file left can declare.
	settled map[nameWant]bool
}

// nameWant is a name in one set of files, such as those of a language.
type nameWant struct{ set, name string }

func NewUnread(total int, paths []string) *Unread {
	u := &Unread{Total: total, left: make(map[string]bool, len(paths)), paths: map[string]bool{}, names: map[nameWant][]string{}, settled: map[nameWant]bool{}}
	for _, path := range paths {
		u.left[path] = true
	}
	return u
}

// Has reports whether a file is not read. Nothing is unread in a nil Unread.
func (u *Unread) Has(path string) bool { return u != nil && u.left[path] }

// Left is how many files are not read.
func (u *Unread) Left() int {
	if u == nil {
		return 0
	}
	return len(u.left)
}

// Paths are the files that are not read, in order.
func (u *Unread) Paths() []string {
	if u == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(u.left))
}

// Read asks for a file.
func (u *Unread) Read(path string) { u.paths[path] = true }

// Settled reports whether no file left of a set can declare name.
func (u *Unread) Settled(set, name string) bool {
	return u.settled[nameWant{set, strings.ToLower(name)}]
}

// Search asks for the files of a set that spell name. Without a name it asks
// for all of them.
func (u *Unread) Search(set, name string, among []string) {
	u.names[nameWant{set, strings.ToLower(name)}] = among
}

// Wanted reports whether anything was asked for.
func (u *Unread) Wanted() bool { return u != nil && len(u.paths)+len(u.names) > 0 }

// Next takes the files that were asked for out of those left. Words gives, for
// each path, which of some words its file holds; a file that it leaves out can
// hold any.
func (u *Unread) Next(words func(paths []string, of map[string]bool) map[string]map[string]bool) []string {
	parts := map[nameWant][]string{}
	of, search := map[string]bool{}, map[string]bool{}
	for want, among := range u.names {
		parts[want] = slices.Collect(Words(want.name))
		for _, part := range parts[want] {
			of[part] = true
		}
		for _, path := range among {
			if len(parts[want]) == 0 {
				u.paths[path] = true
			} else if u.left[path] && !u.paths[path] {
				search[path] = true
			}
		}
	}
	found := words(slices.Sorted(maps.Keys(search)), of)
	for want, among := range u.names {
		for _, path := range among {
			held, known := found[path]
			if search[path] && (!known || !slices.ContainsFunc(parts[want], func(part string) bool { return !held[part] })) {
				u.paths[path] = true
			}
		}
		u.settled[want] = true
	}
	next := make([]string, 0, len(u.paths))
	for path := range u.paths {
		if u.left[path] {
			delete(u.left, path)
			next = append(next, path)
		}
	}
	clear(u.paths)
	clear(u.names)
	slices.Sort(next)
	return next
}

// Words are the words of a text in lower case: letters, digits and underscores.
// A name in another form has several, or none.
func Words(text string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for word := range strings.FieldsFuncSeq(text, func(r rune) bool { return !WordRune(r) }) {
			if !yield(strings.ToLower(word)) {
				return
			}
		}
	}
}

func WordRune(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }

// WordsOf are those of the words that a text holds.
func WordsOf(text string, of map[string]bool) map[string]bool {
	held := map[string]bool{}
	for word := range Words(text) {
		if of[word] {
			held[word] = true
		}
	}
	return held
}
