package portablepython

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// DatabaseRefusal is one distinct refused statement or commit during a Python
// run, with how many times that refusal occurred.
type DatabaseRefusal struct {
	Code      string                    `json:"code,omitempty"`
	Text      string                    `json:"text"`
	Count     int                       `json:"count,omitempty"`
	Reject    *toolrejection.ToolReject `json:"-"`
	Uncertain bool                      `json:"-"`
}

// DatabaseRefusals holds distinct database refusals observed during a Python
// run in first-seen order, bounded by the inline output budget.
type DatabaseRefusals struct {
	Entries []DatabaseRefusal `json:"entries,omitempty"`
	Omitted int               `json:"omitted,omitempty"`
}

// DatabaseEffects holds host-observed statement commits, refusals, and any
// latched copy refusal during a Python run, independent of whether Python
// caught its exceptions.
type DatabaseEffects struct {
	Refusals          []DatabaseRefusal
	OmittedRefusals   int
	UncertainRefusals int
	Confirmed         int
	CopyRefused       *shell.CopyRefusedError
}

// Databases is an invocation-frozen view. Order contains authorized database
// names. Roots maps them to private operands never exposed in guest responses.
// Writable names the roots this invocation stages writes for: the
// intersection of Python's write access and the command's database authority.
// Validate checks the caller and each named database that is used.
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
	// OperationID binds durable commits across connections of this invocation.
	OperationID string
	Close       func()
	// Fault is why the databases could not be opened. Every request then gets
	// this refusal. If the host could not read the namespace either, the run
	// has every form of its name.
	Fault error
	// Refusal returns the host code and the text a guest exception carries for
	// a refused request. The host's database stop owns both.
	Refusal func(error) (code, text string)
	// RefusalDetail builds and renders the full host refusal for a refused
	// statement or commit, from the same renderer as the shell. When set, it
	// takes precedence over Refusal and its structured refusal is retained on
	// the tool response even when Python catches the exception.
	RefusalDetail func(ctx context.Context, rootName string, result shell.Result, err error) DatabaseRefusal
	// CopyState optionally shares invocation copy-refusal and untrusted state
	// with the host caller; when nil, workspaceSession creates a fresh one.
	CopyState *shell.CopyState
	// RecordRequests makes record relations writable for this run. Nil leaves
	// them read-only.
	RecordRequests *shell.RecordRequestHost
	ToolCallID     string
	// RefusalBudgetBytes bounds the total rendered refusal text retained in
	// memory during a run (defaults to DefaultInlineBudgetBytes).
	RefusalBudgetBytes int
}

// writesRecords reports whether this run may change record relations through
// the authorized name.
func (d Databases) writesRecords(name string) bool {
	return d.RecordRequests.AdmitsWrites() && workspace.Name(workspace.RecordsName).Matches(name)
}

// DatabaseOutcome is what became of a program's changes.
type DatabaseOutcome string

const (
	// DatabaseDecided: the changes go through. One of them, or the whole
	// settlement, is not made yet.
	DatabaseDecided DatabaseOutcome = "decided"
	// DatabasePublished: every database and file change is made.
	DatabasePublished DatabaseOutcome = "published"
	// DatabaseIncomplete: what could be made is made, and the rest never will be.
	DatabaseIncomplete DatabaseOutcome = "incomplete"
	// DatabaseRefused: a check, a review or a conflict refused the changes and none was made.
	DatabaseRefused DatabaseOutcome = "refused"
	// DatabaseDiscarded covers a failed program or writes left in an open transaction.
	DatabaseDiscarded DatabaseOutcome = "discarded"
)

// DatabaseRootOutcome is what became of the changes to one database.
type DatabaseRootOutcome struct {
	Root            string          `json:"root"`
	Outcome         DatabaseOutcome `json:"outcome"`
	OperationID     string          `json:"operation_id,omitempty"`
	Generation      int64           `json:"generation,omitempty"`
	PriorGeneration int64           `json:"prior_generation,omitempty"`
	Objects         []string        `json:"objects,omitempty"`
	Digest          string          `json:"digest,omitempty"`
	Code            policycode.Code `json:"code,omitzero"`
	Reason          string          `json:"reason,omitempty"`
}

// DatabaseSettlement is the settlement as a tool result reports it.
type DatabaseSettlement struct {
	Outcome             DatabaseOutcome       `json:"outcome"`
	ExecutionID         string                `json:"execution_id,omitempty"`
	Roots               int                   `json:"roots"`
	DiscardedStatements int                   `json:"discarded_statements,omitempty"`
	RootOutcomes        []DatabaseRootOutcome `json:"root_outcomes,omitempty"`
	Code                policycode.Code       `json:"code,omitzero"`
	Reason              string                `json:"reason,omitempty"`
	Objects             []string              `json:"objects,omitempty"`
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
	if !strings.HasPrefix(raw, prefix+"/") {
		return false, "", false
	}
	// A path under the namespace that names no database stays inside it.
	entry, _ = d.entry(raw)
	return false, entry, true
}

// entry resolves a public address to the authorized name it stands for.
func (d Databases) entry(public string) (string, error) {
	name, err := workspace.ManagedName(d.Namespace, public)
	if err != nil {
		return "", err
	}
	for _, entry := range d.Order {
		if workspace.Name(entry).Matches(name) {
			return entry, nil
		}
	}
	return "", shell.ErrUnknownName
}

// The namespace and basenames are supplied by the captured root frame, and a
// name resolves as it does for command. The guest cannot change these bindings
// by modifying its environment.
func (d Databases) name(public string) string {
	entry, err := d.entry(public)
	if err != nil {
		return ""
	}
	return entry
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
	name, err := b.access.entry(public)
	if err != nil {
		return nil, err
	}
	operand := b.access.Roots[name]
	if operand == "" {
		// A name outside the view is unknown on every route.
		return nil, shell.ErrUnknownName
	}
	if err := b.access.Validate(ctx, name); err != nil {
		return nil, err
	}
	b.used[name] = true
	if !readonly && b.access.writesRecords(name) {
		return b.Broker.Open(ctx, operand, false)
	}
	if !readonly {
		if b.stage == nil || operand != b.operand {
			return nil, errWorkspace
		}
		return b.stage.Lease(ctx)
	}
	if st := b.stages[operand]; st != nil {
		return st.Lease(ctx)
	}
	return b.Broker.Open(ctx, operand, true)
}
