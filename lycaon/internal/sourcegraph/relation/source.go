// Package relation is the boundary between authorized source analysis and SQL.
package relation

import (
	"context"
	"unicode/utf8"
)

// Source holds a lease on one immutable root generation for the invocation.
// Load returns the requested tables and may return additional related tables.
// A missing entry is an error. A present empty slice is a known empty result.
// Values follow the column order of schema.sql. Include the coverage and
// diagnostic records for each table, retaining enumeration gaps on empty sets.
// All returned slices must remain immutable for the lifetime of the lease.
type Source interface {
	Load(ctx context.Context, tables []string) (Snapshot, error)
}

type Snapshot struct {
	// ContentDigest commits the authorized immutable source set for this
	// demand. It excludes invocation IDs and does not replace coverage checks.
	ContentDigest string
	ID            string
	Tables        map[string][][]any
	// Ephemeral marks a snapshot whose result comes from a failed attempt
	// (such as a failed history read or temporary limit) and must not be
	// reused across statements.
	Ephemeral bool
	// Retain pins a scoped projection across interleaved loads until the
	// returned release callback is invoked. Nil when the snapshot is already
	// owned for the lifetime of the source.
	Retain func() func()
	// DefinitionSpans maps definition IDs to their source byte ranges for lazy
	// definitions.body projection.
	DefinitionSpans map[string]DefinitionSpan
}

// SchemaVersion identifies the shared graph and SQL contract.
const SchemaVersion = 1

// Budget accounts host and project allocations together. Release is mandatory
// on every successful reservation, including invocation cancellation. The root
// is empty for what a cache keeps for every reader.
type Budget interface {
	Reserve(ctx context.Context, rootID string, n int64) (release func(), err error)
}

type roomKey struct{}

// WithRoom asks a load to leave n bytes of its account free beside everything
// its answer keeps. Work the load releases before returning may use them.
func WithRoom(ctx context.Context, n int64) context.Context {
	return context.WithValue(ctx, roomKey{}, n)
}

// Room is what the caller of this load still has to charge for its answer.
func Room(ctx context.Context) int64 {
	n, _ := ctx.Value(roomKey{}).(int64)
	return n
}

// LimitedSource answers a demand whose loaded snapshot the caller could not
// admit. Trim releases analysis kept only for reuse by later statements and
// reports whether anything was released; returned rows stay valid.
// LoadLimited returns the demanded tables with every input omitted, so no
// evidence row is published and coverage stays incomplete.
type LimitedSource interface {
	Source
	Trim() bool
	LoadLimited(ctx context.Context, tables []string) (Snapshot, error)
}

// PathLocal returns true when row identity, values and coverage depend only
// on the selected file and its pinned generation.
func PathLocal(table string) bool {
	return table == "nodes" || table == "files" || table == "definitions" || table == "lines"
}

// PathSource may answer a proven literal equality on a root-relative path.
// A subset never covers another path,
// another statement's full scan, or the resolution dependencies of a call.
// The returned identity and original bytes belong to the same Source lease.
type PathSource interface {
	Source
	LoadPath(ctx context.Context, tables []string, path string) (Snapshot, error)
}

// PrefixLocal reports whether each row's path names the file whose analysis
// produced the row, so a path prefix selects whole files.
func PrefixLocal(table string) bool {
	switch table {
	case "nodes", "definitions", "lines", "refs", "imports", "calls", "unresolved_calls", "coverage", "diagnostics":
		return true
	}
	return false
}

// PrefixSource may answer a proven case-insensitive ASCII prefix predicate on
// the path of each row's own file, as SQL LIKE 'prefix%' matches it. Only
// files that can match have rows and coverage in the snapshot. A call into
// another file is resolved as it is for the whole project.
type PrefixSource interface {
	Source
	LoadPrefix(ctx context.Context, tables []string, prefix string) (Snapshot, error)
}

// MatchesPrefix reports whether SQL LIKE prefix||'%' can match path. As in
// SQLite's built-in LIKE, _ is any one character and only ASCII letters fold.
func MatchesPrefix(path, prefix string) bool {
	rest, ok := match(path, prefix)
	return ok && rest == ""
}

// OnWayToPrefix reports whether SQL LIKE prefix||'%' can match a path below dir.
func OnWayToPrefix(dir, prefix string) bool {
	_, ok := match(dir+"/", prefix)
	return ok
}

// match compares until one side ends and returns what is left of prefix.
func match(path, prefix string) (string, bool) {
	for path != "" && prefix != "" {
		size := 1
		if prefix[0] == '_' {
			_, size = utf8.DecodeRuneInString(path)
		} else if lower(path[0]) != lower(prefix[0]) {
			return prefix, false
		}
		path, prefix = path[size:], prefix[1:]
	}
	return prefix, true
}

// FoldCase gives prefixes that differ only in the case of ASCII letters one spelling.
func FoldCase(prefix string) string {
	folded := []byte(prefix)
	for i, c := range folded {
		folded[i] = lower(c)
	}
	return string(folded)
}

func lower(b byte) byte {
	if 'A' <= b && b <= 'Z' {
		return b + 'a' - 'A'
	}
	return b
}

// Question is the part of a relation that a statement can use. Path is a whole
// path, Prefix the start of one and Callee a qualified name. Name and Qualified
// select definitions, and Module imports.
type Question struct{ Path, Prefix, Callee, Name, Qualified, Module string }

// QuestionSource answers a question without the rows it leaves out. Coverage
// and diagnostics then speak of the question alone. Its second result is false
// when the source can only answer through Load and its narrower forms.
type QuestionSource interface {
	Source
	LoadQuestion(ctx context.Context, tables []string, q Question) (Snapshot, bool, error)
	// TooLarge is the refusal of the last answered question, for a caller that
	// has no room for its rows.
	TooLarge() error
}

// TooLarge refuses a question before its answer exists. Calls is how many it
// needs, or zero when the rows did not fit. Within is a directory that narrows
// the question enough, when there is one.
type TooLarge struct {
	Question     Question
	Calls, Limit int
	Within       string
}

func (e *TooLarge) Error() string { return "question needs more than one answer may hold" }

// Filling ends a question that needs more files than are read so far, while a
// project is read for the first time. Read of Total files have been.
type Filling struct{ Read, Total int }

func (e *Filling) Error() string { return "the files are still being read for the first time" }
