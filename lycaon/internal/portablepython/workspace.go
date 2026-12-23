package portablepython

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Databases is an invocation-frozen view. Order contains authorized database
// names. Roots maps them to private operands never exposed in guest responses.
// Writable names the roots this invocation stages writes for: the
// intersection of Python's write access and the command's database authority.
type Databases struct {
	Namespace       string
	Order           []string
	Roots           map[string]string
	Writable        map[string]bool
	Broker          shell.Broker
	Budget          relation.Budget
	Validate        func(context.Context) error
	Origin          relation.Origin
	OperationID     string
	Previews        map[string]shell.Previews
	Close           func()
	AdmitWrite      func(ctx context.Context, rootName string, w shell.Write) error
	Screen          func(string) (string, int)
	ScreenKey       []byte
	SettlementStore *SettlementReceiptStore
	SettlementScope SettlementScope
	StepHook        func(ctx context.Context, step string) error
}

// DatabaseOutcome is the typed result for an invocation's staged database
// changes at settlement.
type DatabaseOutcome string

const (
	// DatabaseCommitting: durable intent recorded before side effects; reconciled on crash recovery.
	DatabaseCommitting DatabaseOutcome = "committing"
	// DatabasePublished: staged changes committed cleanly (and any file overlay published).
	DatabasePublished DatabaseOutcome = "published"
	// DatabaseRefused: preflight, approval, or conflict refused settlement; nothing published.
	DatabaseRefused DatabaseOutcome = "refused"
	// DatabasePartialSettlement: database committed, but file overlay conflicted or a later root failed.
	DatabasePartialSettlement DatabaseOutcome = "partial_settlement"
	// DatabaseOverlayPending: database committed with file overlay queued in the durable outbox.
	DatabaseOverlayPending DatabaseOutcome = "overlay_pending"
	// DatabaseInterrupted: settlement was interrupted; CommittedSteps records what committed.
	DatabaseInterrupted DatabaseOutcome = "interrupted"
	// DatabaseDiscarded: the program did not finish cleanly, so its staged changes were discarded.
	DatabaseDiscarded DatabaseOutcome = "discarded"
	// DatabaseUnpublished: legacy constant retained for callers checking unpublished status.
	DatabaseUnpublished DatabaseOutcome = "staged_unpublished"
)

// DatabaseRootOutcome records the per-root settlement outcome for a multi-root
// or single-root invocation.
type DatabaseRootOutcome struct {
	Root              string                    `json:"root"`
	Outcome           DatabaseOutcome           `json:"outcome"`
	OperationID       string                    `json:"operation_id,omitempty"`
	Generation        int64                     `json:"generation,omitempty"`
	PriorGeneration   int64                     `json:"prior_generation,omitempty"`
	Objects           []string                  `json:"objects,omitempty"`
	Destructive       bool                      `json:"destructive,omitempty"`
	Digest            string                    `json:"digest,omitempty"`
	Code              string                    `json:"code,omitempty"`
	Reason            string                    `json:"reason,omitempty"`
	RestoreAvailable  bool                      `json:"restore_available,omitempty"`
	RestoreGeneration int64                     `json:"restore_generation,omitempty"`
	Review            *shell.StagedReviewRecord `json:"review,omitempty"`
}

// DatabaseSettlement reports the typed outcome of an invocation's settlement.
type DatabaseSettlement struct {
	Outcome             DatabaseOutcome       `json:"outcome"`
	ExecutionID         string                `json:"execution_id,omitempty"`
	Roots               int                   `json:"roots"`
	DiscardedStatements int                   `json:"discarded_statements,omitempty"`
	RootOutcomes        []DatabaseRootOutcome `json:"root_outcomes,omitempty"`
	OverlayPending      bool                  `json:"overlay_pending,omitempty"`
	RestoreAvailable    bool                  `json:"restore_available,omitempty"`
	Code                string                `json:"code,omitempty"`
	Reason              string                `json:"reason,omitempty"`
	Objects             []string              `json:"objects,omitempty"`
	CommittedSteps      []string              `json:"committed_steps,omitempty"`
}

// ErrDatabaseUnpublished keeps a clean program with staged database changes
// from publishing its file changes alone or reading as a success.
var ErrDatabaseUnpublished = errors.New("staged database changes were not published")

// WorkspaceUsage is a value-free record of host work, independent of whether
// Python caught an exception. It contains no identities or guest data.
type WorkspaceUsage struct {
	Requests, Statements, Rows, Partial, Bytes, Refused int
}

// The namespace and basenames are supplied by the captured root frame, and a
// name resolves as it does for command. The guest cannot change these bindings
// by modifying its environment.
func (d Databases) name(public string) string {
	if len(public) < 2 || (public[0] != '$' && public[0] != '@') {
		return ""
	}
	prefix := d.Namespace + "/"
	if !strings.HasPrefix(public[1:], prefix) {
		return ""
	}
	name := public[len(prefix)+1:]
	for _, entry := range d.Order {
		if workspace.Name(entry).Matches(name) {
			return entry
		}
	}
	return ""
}

func (d Databases) operand(public string) string { return d.Roots[d.name(public)] }

// guestBroker opens committed roots read-only. A staged connection opens its
// one staged image, bound to its operand, and nothing else for writing.
type guestBroker struct {
	shell.Broker
	access  Databases
	stage   shell.Staging
	operand string
}

func (b guestBroker) Open(ctx context.Context, public string, readonly bool) (*shell.Lease, error) {
	operand := b.access.operand(public)
	if operand == "" || b.access.Validate(ctx) != nil {
		return nil, errWorkspace
	}
	if !readonly {
		if b.stage == nil || operand != b.operand {
			return nil, errWorkspace
		}
		return b.stage.Lease(ctx)
	}
	return b.Broker.Open(ctx, operand, true)
}
