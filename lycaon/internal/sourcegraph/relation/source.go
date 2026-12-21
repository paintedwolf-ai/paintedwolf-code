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
}

// SchemaVersion identifies the shared graph and SQL contract.
const SchemaVersion = 1

// Budget accounts host and project allocations together. Release is mandatory
// on every successful reservation, including invocation cancellation.
type Budget interface {
	Reserve(ctx context.Context, rootID string, n int64) (release func(), err error)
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

// CalleeSource may specialize a proven exact qualified-name predicate on
// calls. The result remains scoped to this literal and immutable generation.
// The proof must preserve unresolved-site and missing-coverage evidence.
type CalleeSource interface {
	Source
	LoadCallee(ctx context.Context, tables []string, qualifiedName string) (Snapshot, error)
}
