// Package relation is the boundary between authorized source analysis and SQL.
package relation

import (
	"context"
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
	// Retain pins a scoped projection across interleaved loads until the
	// returned release callback is invoked. Nil when the snapshot is already
	// owned for the lifetime of the source.
	Retain func() func()
}

// SchemaVersion identifies the shared graph and SQL contract.
const SchemaVersion = 1

// Budget accounts host and project allocations together. Release is mandatory
// on every successful reservation, including invocation cancellation.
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
	return table == "nodes" || table == "files" || table == "definitions"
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
	case "nodes", "definitions", "refs", "imports", "calls", "unresolved_calls", "coverage", "diagnostics":
		return true
	}
	return false
}

// PrefixSource may answer a proven case-insensitive ASCII prefix predicate on
// the path of each row's own file, as SQL LIKE 'prefix%' matches it. Only
// files that can match are analyzed; the rest stay out of the snapshot's
// rows and coverage, and a call that needs one of them is unresolved.
type PrefixSource interface {
	Source
	LoadPrefix(ctx context.Context, tables []string, prefix string) (Snapshot, error)
}

// MatchesPrefix reports whether SQL LIKE prefix||'%' can match path. It
// folds ASCII letters only, as SQLite's built-in LIKE does.
func MatchesPrefix(path, prefix string) bool {
	return len(path) >= len(prefix) && FoldPrefix(path[:len(prefix)]) == FoldPrefix(prefix)
}

// FoldPrefix is the same for all prefixes that match the same paths.
func FoldPrefix(prefix string) string {
	folded := []byte(prefix)
	for i, b := range folded {
		if 'A' <= b && b <= 'Z' {
			folded[i] = b + 'a' - 'A'
		}
	}
	return string(folded)
}

// CalleeSource may specialize a proven exact qualified-name predicate on
// calls. The result remains scoped to this literal and immutable generation.
// The proof must preserve unresolved-site and missing-coverage evidence.
type CalleeSource interface {
	Source
	LoadCallee(ctx context.Context, tables []string, qualifiedName string) (Snapshot, error)
}

// Question is the part of a relation that a statement can use. Path is a whole
// path, Prefix the start of one and Callee a qualified name.
type Question struct{ Path, Prefix, Callee string }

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
