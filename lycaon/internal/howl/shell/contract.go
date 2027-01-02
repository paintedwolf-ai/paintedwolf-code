// Package shell implements the managed, noninteractive SQLite command.
package shell

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/lycaon/lycaon/internal/recordcommits"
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
	// WrittenOut says that the agent's command contains the statements as they
	// are, so a value comes from their text or from what they read.
	WrittenOut bool
	// CopyState optionally shares host-invocation copy-refusal and untrusted
	// state across multiple connections or readers in one invocation.
	CopyState *CopyState
	// Records makes record relations writable for the tool call. Nil leaves
	// every record relation read-only.
	Records *RecordRequests
	// Code makes code tables (lines, definitions, files) writable for the tool
	// call. Nil leaves every code table read-only.
	Code *CodeWriteHost
	// Secrets knows the secrets that the script's text stands for. Nil means none.
	Secrets SecretText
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
	// Staged marks a writable invocation's private copy of a committed root.
	// Commits stay in the copy. Staged receives the opening schema baseline,
	// committed changes at every commit, final close state, or capture failure.
	Staged    func(StagedClose) error
	Validate  func(context.Context) error
	Authorize func(context.Context, string) error
	Close     func() error
}

// Stager is a broker that can give a writable invocation a staged image of
// a committed root. Read-only roots and views refuse with ErrReadOnlyRoot.
type Stager interface {
	Stage(ctx context.Context, operand string) (Staging, error)
}

// Staging owns one invocation's staged image of one root. Each connection
// takes a Lease in turn. Close discards the image.
type Staging interface {
	Lease(context.Context) (*Lease, error)
	Changes() (StagedChanges, error)
	Path() string
	Close() error
}

// Holder is a broker that can save changes to several databases together. Every
// change is complete in a prepared image before any database changes.
type Holder interface {
	Hold(ctx context.Context, stages []Staging) (Held, error)
}

// Held owns the writers of the databases one program changed. As a Broker it
// opens their prepared images, so CommitStaged imports into those. Once Seal
// has returned, no other work can keep a prepared image from being placed.
type Held interface {
	Broker
	// Seal takes the operation that CommitStaged used for each root.
	Seal(ctx context.Context, operations map[string]string) ([]PreparedImage, error)
	Place(ctx context.Context, image PreparedImage) error
	// Release gives the writers back. An image stays if a decided change still
	// needs it.
	Release(ctx context.Context)
}

// PreparedImage is a database as one program leaves it. Prior is the
// generation it replaces, or -1 for a database that has no file yet.
type PreparedImage struct {
	RootID    string `json:"root_id"`
	Image     string `json:"image"`
	Operation string `json:"operation"`
	Prior     int64  `json:"prior"`
}

// ErrReplaced reports that a prepared image or the database it was made for is
// gone, so the change can never be placed.
var ErrReplaced = classify(Recovery, errors.New("the database this change was made for is gone"))

// StagedClose is one staged connection's contribution. Opened and Closed
// digest the agent-writable schema when the connection opened and closed.
type StagedClose struct {
	Changeset       []byte
	Opened, Closed  [32]byte
	Committed       bool
	Failed          bool
	DroppedTables   []string
	SequenceChanged bool
	Written         bool
	// Inputs names each other root the committed statements read and the
	// generation it held then, or -1 for evidence without a live lease.
	Inputs map[string]int64
}

// StagedChanges is everything an invocation staged. Generation is the base
// generation read with the copy, or -1 when the root had no image yet.
type StagedChanges struct {
	Changeset       []byte
	BaseSchema      [32]byte
	SchemaChanged   bool
	SequenceChanged bool
	DroppedTables   []string
	Written         bool
	Generation      int64
	Inputs          map[string]int64
}

// Empty reports whether nothing would change on publication.
func (c StagedChanges) Empty() bool {
	return len(c.Changeset) == 0 && !c.SchemaChanged && !c.SequenceChanged && len(c.DroppedTables) == 0 && !c.Written
}

// ErrReadOnlyRoot is the refusal to stage a root the view may only read.
var ErrReadOnlyRoot = classify(ReadOnly, errors.New("read-only database root"))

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
	// Records holds what became of each commit's record requests. A part that
	// waits for the end of the call has no outcome here.
	Records []recordcommits.Record
	// Asked counts the rows that commits of record requests asked each operation
	// for, also when they were refused.
	Asked    []api.CommandDatabaseWrite
	Evidence []Source
	// Ran distinguishes an admission refusal from a stop during execution,
	// including read-only and rolled-back work.
	Ran bool
	// changedRecords and didOther say what the admitted statements were for.
	changedRecords, didOther bool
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
	// ShownEnds lists the work whose end the rows written to stdout showed.
	ShownEnds []recordrelations.End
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

// OnlyChangedRecords reports that every statement asked for a change of record
// rows, also when it matched none. Transaction control and ATTACH do not count.
func (r Result) OnlyChangedRecords() bool {
	return r.changedRecords && !r.didOther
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

// ask counts the requests of one commit by operation.
func (r *Result) ask(requests []recordrelations.WriteRequest) {
	for _, request := range requests {
		i := slices.IndexFunc(r.Asked, func(w api.CommandDatabaseWrite) bool { return w.Operation == request.Operation })
		if i < 0 {
			i = len(r.Asked)
			r.Asked = append(r.Asked, api.CommandDatabaseWrite{Operation: request.Operation})
		}
		r.Asked[i].Rows++
	}
}

// Reads is what the completed statements read, empty when none completed, and
// the record changes asked for.
func (r Result) Reads() *api.CommandDatabaseReads {
	out := &api.CommandDatabaseReads{Statements: []api.CommandDatabaseStatement{}, Writes: r.Asked}
	for _, stmt := range r.Statements {
		out.Statements = append(out.Statements, stmt.Read)
	}
	return out
}

// Confirmed counts the commits that must not be replayed: saved root commits,
// and record commits that changed a row or wait for the end of the call.
func (r Result) Confirmed() int {
	n := len(r.Commits)
	for _, rec := range r.Records {
		if rec.RootID == "" && (rec.Changed() || rec.State == recordcommits.Committed) {
			n++
		}
	}
	return n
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
