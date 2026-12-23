package portablepython

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Databases is an invocation-frozen view. Order contains authorized database
// names. Roots maps them to private operands never exposed in guest responses.
// Writable names the roots this invocation stages writes for: the
// intersection of Python's write access and the command's database authority.
type Databases struct {
	Namespace string
	Order     []string
	Roots     map[string]string
	Writable  map[string]bool
	Broker    shell.Broker
	Budget    relation.Budget
	// Validate confirms that Python may still use session databases and that
	// each named root is still the one this invocation was given. A change to a
	// root the program never used is not its concern.
	Validate func(ctx context.Context, roots ...string) error
	Origin   relation.Origin
	// OperationID binds durable commits across connections of this run.
	OperationID     string
	Previews        map[string]shell.Previews
	Close           func()
	AdmitWrite      func(ctx context.Context, rootName string, w shell.Write) error
	Screen          func(string) (string, int)
	ScreenKey       []byte
	SettlementStore *SettlementReceiptStore
	SettlementScope SettlementScope
	StepHook        func(ctx context.Context, step string) error
	// Refusal is the typed token a guest exception carries for a refused
	// request. The host's database stop owns its code and facts.
	Refusal func(error) string
	// RefusalCode optionally returns the structured host refusal code carried
	// alongside Refusal on the guest exception.
	RefusalCode func(error) string
	// CopyState optionally shares invocation copy-refusal and untrusted state
	// with the host caller; when nil, workspaceSession creates a fresh one.
	CopyState *shell.CopyState
	// RecordRequests makes record relations writable for this run. Nil leaves
	// them read-only.
	RecordRequests *shell.RecordRequestHost
	ToolCallID     string
}

// recordsWritable reports whether name is the record database and this run may
// change what it shows.
func (d Databases) recordsWritable(name string) bool {
	return name == workspace.RecordsName && d.RecordRequests != nil && d.RecordRequests.Store != nil && len(d.RecordRequests.WritableRecords) > 0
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
	Code              policycode.Code           `json:"code,omitzero"`
	Reason            string                    `json:"reason,omitempty"`
	RestoreAvailable  bool                      `json:"restore_available,omitempty"`
	RestoreGeneration int64                     `json:"restore_generation,omitempty"`
	Review            *shell.StagedReviewRecord `json:"review,omitempty"`
}

// DatabaseSettlement reports the typed outcome of an invocation's settlement.
type DatabaseSettlement struct {
	Outcome             DatabaseOutcome `json:"outcome"`
	ExecutionID         string          `json:"execution_id,omitempty"`
	Roots               int             `json:"roots"`
	DiscardedStatements int             `json:"discarded_statements,omitempty"`
	// RecordCommits counts commits to the record database. Each took effect
	// when the program made it, whatever became of the staged roots.
	RecordCommits    int                   `json:"record_commits,omitempty"`
	RootOutcomes     []DatabaseRootOutcome `json:"root_outcomes,omitempty"`
	OverlayPending   bool                  `json:"overlay_pending,omitempty"`
	RestoreAvailable bool                  `json:"restore_available,omitempty"`
	Code             policycode.Code       `json:"code,omitzero"`
	Reason           string                `json:"reason,omitempty"`
	Objects          []string              `json:"objects,omitempty"`
	CommittedSteps   []string              `json:"committed_steps,omitempty"`
}

// protectedOperations are the ordinary file operations the guest reports on a
// namespace path before the host ends the run.
var protectedOperations = []string{"open", "remove", "rename", "copy", "link", "chmod", "mkdir"}

// WorkspaceUsage is a value-free record of host work, independent of whether
// Python caught an exception. It contains no identities or guest data.
type WorkspaceUsage struct {
	Requests, Statements, Rows, Partial, Bytes, Refused int
}

// ResolveNamespacePath is the single exact namespace boundary resolver for
// managed guest database requests (list, stat, and protected). It enforces a
// component boundary so adjacent names like @db2 never match namespace db.
func (d Databases) ResolveNamespacePath(raw string) (isDir bool, entry string, inNamespace bool) {
	prefix := "@" + d.Namespace
	if raw == prefix {
		return true, "", true
	}
	rest, ok := strings.CutPrefix(raw, prefix+"/")
	if !ok {
		return false, "", false
	}
	if rest != "" && !strings.Contains(rest, "/") {
		for _, existing := range d.Order {
			if workspace.Name(existing).Matches(rest) {
				return false, existing, true
			}
		}
	}
	return false, "", true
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

// validator checks one root, for work that outlives the program's session.
func (d Databases) validator(root string) func(context.Context) error {
	if d.Validate == nil {
		return nil
	}
	return func(ctx context.Context) error { return d.Validate(ctx, root) }
}

func (d Databases) operand(public string) string { return d.Roots[d.name(public)] }

// guestBroker opens roots read-only. A staged connection opens its one staged
// image, bound to its operand, and nothing else for writing. A root this
// program already staged is read from that image, so an attachment sees the
// program's own committed work as sqlite3 would.
type guestBroker struct {
	shell.Broker
	access  Databases
	stages  map[string]shell.Staging
	used    map[string]bool
	stage   shell.Staging
	operand string
}

func (b guestBroker) Open(ctx context.Context, public string, readonly bool) (*shell.Lease, error) {
	name := b.access.name(public)
	operand := b.access.Roots[name]
	if operand == "" {
		// A name outside the view is unknown on every route.
		return nil, shell.ErrUnknownName
	}
	if err := b.access.Validate(ctx, name); err != nil {
		return nil, err
	}
	b.used[name] = true
	switch {
	case readonly:
		if st := b.stages[operand]; st != nil {
			return st.Lease(ctx)
		}
		return b.Broker.Open(ctx, operand, true)
	case b.access.recordsWritable(name):
		// Record requests have a commit store of their own and are never staged.
		return b.Broker.Open(ctx, operand, false)
	case b.stage != nil && operand == b.operand:
		return b.stage.Lease(ctx)
	}
	return nil, errWorkspace
}
