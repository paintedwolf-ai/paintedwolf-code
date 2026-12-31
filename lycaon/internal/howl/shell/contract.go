// Package shell implements the managed, noninteractive SQLite command.
package shell

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// Invocation carries the fully expanded argv excluding the command name.
// OperationID is assigned by the host and must survive delivery retries.
type Invocation struct {
	Args           []string
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Broker         Broker
	Budget         relation.Budget
	OperationID    string
	// CopyState optionally shares host-invocation copy-refusal and untrusted
	// state across multiple connections or readers in one invocation.
	CopyState *CopyState
}

// Broker resolves operands by identity and supplies private, non-agent paths.
// Once dispatched here, a failed open can never retry as a device invocation.
type Broker interface {
	Open(ctx context.Context, operand string, readonly bool) (*Lease, error)
	// Guard revalidates every bound root and transitive dependency under one
	// lock shared with root changes before delivering a batch or committing.
	Guard(ctx context.Context, rootIDs []string, publish func() error) error
}

// Lease controls broker storage for one peer or main. RootID identifies the
// session, scope and attachment incarnation.
type Lease struct {
	RootID string
	Path   string
	Source relation.Source
	// RecordReaders binds the record relations this root serves. Nil binds none.
	RecordReaders *recordrelations.Readers
	// Reach pins per-relation reach, execution-capability and topology rules
	// for this lease. Nil means unrestricted.
	Reach    *recordrelations.Reach
	ReadOnly bool
	// New grants exclusive bootstrap authority. Memory additionally
	// forbids disk creation and requires a read-only user connection.
	New, Memory bool
	// Records marks the reserved records entry. It has no source and no
	// storage: New, Memory and ReadOnly are always set with it.
	Records bool
	// Acquire reserves a writer slot and rollback journal until settlement.
	Acquire func(context.Context) (release func(), err error)
	// Publish checks the projected database bytes under a session-wide
	// publication lock, calls commit at most once and returns its result.
	Publish     func(context.Context, int64, func() error) error
	Initialized func(context.Context) error
	Validate    func(context.Context) error
	Close       func() error
}

type Result struct {
	Status             int
	IncompleteEvidence bool
	OutputTruncated    bool
	// Untrusted is true when any cursor fetched a row with its untrusted flag
	// set while an untrusted column of that relation was in the statement's
	// read set.
	Untrusted bool
	// UnresolvedCalls counts call sites that incomplete reads of calls
	// omitted because no unique callee was proven. They are listed in
	// unresolved_calls.
	UnresolvedCalls int64
	// LimitedFiles counts files that incomplete reads left out at the
	// resource limit. LimitedUnscoped reports that one of those reads was of
	// a relation a path prefix does not narrow.
	LimitedFiles    int64
	LimitedUnscoped bool
	Commits         []Commit
	Evidence        []Source
	// Ran distinguishes an admission refusal from a stop during execution,
	// including read-only and rolled-back work.
	Ran bool
	// Statements records each completed statement's typed status and
	// resource-limit attribution before stderr formatting.
	Statements []StatementResult
	// Coverage holds typed incompleteness entries reported by record readers.
	Coverage []recordrelations.CoverageEntry
	// CoverageTable names the table a later statement of the invocation can read
	// Coverage from, or is empty when no records database is attached.
	CoverageTable         string
	UncreditedRecordReads []UncreditedRecordRead
	// RecordPins lists the records whose rows were written to stdout.
	RecordPins []RecordPin
	// UnlistedValues names the closed columns whose compared value left a
	// completed statement without rows.
	UnlistedValues []UnlistedValue
}

// UnlistedValue is one closed column with the values it can hold. The compared
// value itself is not carried.
type UnlistedValue struct {
	Relation, Column string
	Allowed          []string
}

// RecordPin names one delivered record and the key of the root whose database
// served it.
type RecordPin struct {
	Source toolcontract.SourcePin
	Root   string
}

// UncreditedRecordRead records an evidence relation read that did not earn
// delivery credit and the typed reason why. Root is the key of the root whose
// database served it, or empty when several did.
type UncreditedRecordRead struct {
	Relation     string
	EvidenceKind string
	Reason       string
	Root         string

	servedBy string
}

// StatementResult holds one completed statement's typed identity, status,
// and resource-limit attribution before stderr formatting.
type StatementResult struct {
	Index              int
	Status             int
	IncompleteEvidence bool
	UnresolvedCalls    int64
	LimitedFiles       int64
	LimitedUnscoped    bool
	Read               api.CommandDatabaseStatement
}

// PrefixNarrows reports files left out at the resource limit only by reads
// of relations that a path LIKE 'dir/%' statement analyzes for dir alone.
func (r Result) PrefixNarrows() bool {
	return r.LimitedFiles > 0 && !r.LimitedUnscoped
}

// CoverageGaps lists each relation and reason of Coverage once, in order.
func (r Result) CoverageGaps() []recordrelations.CoverageEntry {
	var gaps []recordrelations.CoverageEntry
	for _, entry := range r.Coverage {
		gap := recordrelations.CoverageEntry{Relation: entry.Relation, Reason: entry.Reason}
		if !slices.Contains(gaps, gap) {
			gaps = append(gaps, gap)
		}
	}
	return gaps
}

// Partial describes delivery completeness independently of exit status. A
// later failure can follow partial evidence, committed data or clipped rows.
func (r Result) Partial() bool { return r.IncompleteEvidence || r.OutputTruncated }

// Reads is what the completed statements read; it is empty when none completed.
func (r Result) Reads() *api.CommandDatabaseReads {
	out := &api.CommandDatabaseReads{Statements: []api.CommandDatabaseStatement{}}
	for _, stmt := range r.Statements {
		out.Statements = append(out.Statements, stmt.Read)
	}
	return out
}

type Commit struct {
	// Ordinal distinguishes independent commits within a retried operation.
	inputs      string
	Ordinal     int
	Generation  int64
	OperationID string
	Partial     bool
}

// EvidenceNote is the diagnostic suffix of an incomplete statement and of
// the invocation status line. It names unresolved_calls only when an
// incomplete read of calls omitted sites, and resource_limit_files only
// when reads left files out at the resource limit.
func EvidenceNote(unresolved, limited int64) string {
	note := ""
	if unresolved > 0 {
		note += fmt.Sprintf(" unresolved_calls=%d", unresolved)
	}
	if limited > 0 {
		note += fmt.Sprintf(" resource_limit_files=%d", limited)
	}
	return note
}
