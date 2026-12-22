// Package shell implements the managed, noninteractive SQLite command.
package shell

import (
	"context"
	"errors"
	"fmt"
	"io"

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
	RootID   string
	Path     string
	Source   relation.Source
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
	// UnresolvedCalls counts call sites that incomplete reads of calls
	// omitted because no unique callee was proven. They are listed in
	// unresolved_calls.
	UnresolvedCalls int64
	Commits         []Commit
	Evidence        []Source
}

// Partial describes delivery completeness independently of exit status. A
// later failure can follow partial evidence, committed data or clipped rows.
func (r Result) Partial() bool { return r.IncompleteEvidence || r.OutputTruncated }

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

// UnresolvedNote is the diagnostic suffix naming unresolved_calls. It is
// empty unless an incomplete read of calls omitted sites.
func UnresolvedNote(n int64) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf(" unresolved_calls=%d", n)
}
