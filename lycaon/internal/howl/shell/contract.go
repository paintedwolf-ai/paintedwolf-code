// Package shell implements the managed, noninteractive SQLite command.
package shell

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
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
	Origin         relation.Origin
	// Binding is a digest of the reviewed request, including its destination.
	Binding    string
	Previews   Previews
	AdmitWrite func(context.Context, Write) error
	// ValidateRequests optionally validates and reserves staged host requests
	// before SQLite commits, causing no visible host effect on failure.
	ValidateRequests func(context.Context, []HostRequest) error
	// ApplyRequests durably settles host-owned requests after their owning SQL
	// transaction commits. Staging or committing host requests without an owner
	// fails closed.
	ApplyRequests func(context.Context, []HostRequest) error
	// IsMintedID reports whether id is a genuinely host-minted identifier for
	// (table, column). When nil, minted-ID columns default to protected.
	IsMintedID func(table, column, id string) bool
	// CopyState optionally shares host-invocation copy-refusal and untrusted
	// state across multiple connections or readers in one invocation.
	CopyState *CopyState
	// Records makes record relations writable for the tool call. Nil leaves
	// every record relation read-only.
	Records *RecordRequests
	// DeadlineAfter optionally supplies statement deadline timers in place of
	// the wall clock. Production callers leave it nil.
	DeadlineAfter func(time.Duration) (<-chan time.Time, func())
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
// session, scope and attachment incarnation. Authorize checks historical
// dependencies by opaque ID, including peers absent from the SQL connection.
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
	Records  []recordcommits.Record
	Evidence []Source
	// Statements records each completed statement's typed status and
	// resource-limit attribution before stderr formatting.
	Statements []StatementResult
	// Coverage holds typed incompleteness entries reported by record readers.
	Coverage              []recordrelations.CoverageEntry
	UncreditedRecordReads []UncreditedRecordRead
}

// UncreditedRecordRead records an evidence relation read that did not earn
// delivery credit and the typed reason why.
type UncreditedRecordRead struct {
	Relation     string
	EvidenceKind string
	Reason       string
	DirectQuery  string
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
}

// PrefixNarrows reports files left out at the resource limit only by reads
// of relations that a path LIKE 'dir/%' statement analyzes for dir alone.
func (r Result) PrefixNarrows() bool {
	return r.LimitedFiles > 0 && !r.LimitedUnscoped
}

// Partial describes delivery completeness independently of exit status. A
// later failure can follow partial evidence, committed data or clipped rows.
func (r Result) Partial() bool { return r.IncompleteEvidence || r.OutputTruncated }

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
	// Affected records direct user DML changes only. DDL and host work do not count.
	Affected      int64
	AffectedKnown bool
	// Ordinal distinguishes independent commits within a retried operation.
	inputs      string
	Ordinal     int
	Generation  int64
	OperationID string
	Partial     bool
}

// Write is the actual prepared operation. Admission is synchronous and
// noninteractive. No lock may be held while awaiting user approval.
type Write struct {
	Effects map[string]string
	// Prefix binds preceding SQL, dot commands, parameter directives, attachments
	// and consumed evidence. Peers uses -1 for a detached historical dependency.
	Prefix              string
	Peers               map[string]int64
	Sources             []Source
	RootID, SQL, Digest string
	Generation          int64
	Objects             []string
	Parameters          map[string]any
	PriorRows           map[string]int64
	ResultingRows       map[string]int64
	Destructive         bool
	Review              *StagedReviewRecord
}

// Previews belongs to the host. Enqueue must deduplicate by PlanID across
// process restarts and may only queue preview preparation. Catalog returns
// authorized edit_plans and edit_hunks rows in public schema order.
type Previews interface {
	Enqueue(context.Context, relation.Intent) error
	Catalog(ctx context.Context, rootID string) (map[string][][]any, error)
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
