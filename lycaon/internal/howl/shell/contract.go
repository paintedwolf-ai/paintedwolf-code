// Package shell implements the managed, noninteractive SQLite command.
package shell

import (
	"context"
	"fmt"
	"io"
	"time"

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
	// SessionID, SessionIncarnation, and Principal bind durable request
	// reservations and recovery replay to one session incarnation and actor.
	SessionID          string
	SessionIncarnation string
	Principal          string
	// RequestState optionally shares invocation-wide commit ordinal allocation
	// and deferred invocation_end settlement across multiple connections.
	// When nil, CopyState.RequestState() is used.
	RequestState *RequestInvocationState
	// WritableRecords declares the record relations writable in this invocation
	// (empty in Ask mode or for profiles without write reach).
	WritableRecords map[string]recordrelations.WriteSpec
	// ReservedRequestNames lists request-relation names that cannot be shadowed
	// by TEMP or attached objects on any connection of the invocation.
	ReservedRequestNames []string
	// IDMinter allocates session-monotonic, never-reused IDs for host-owned ID
	// columns on INSERT.
	IDMinter func(ctx context.Context, relation, column string) (any, error)
	// RequestSettler settles staged record-relation requests at COMMIT (and
	// invocation_end) through the shared 2-phase reservation/validate/apply seam.
	RequestSettler RequestSettler
	// Recovery optionally supplies fenced recovery config for draining
	// crash-surviving record commit witnesses on writable root reopen.
	// Ordinary reads never invoke recovery.
	Recovery *RecoveryConfig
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
	Validate    func(context.Context) error
	Authorize   func(context.Context, string) error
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
	Commits         []Commit
	RequestCommits  []SettlementOutcome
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
	Destructive         bool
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
