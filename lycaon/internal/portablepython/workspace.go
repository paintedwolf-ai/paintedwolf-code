package portablepython

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/shell"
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
	Validate  func(context.Context) error
}

// DatabaseOutcome is the typed result for an invocation's staged database
// changes at settlement.
type DatabaseOutcome string

const (
	// DatabaseUnpublished: the program finished cleanly, but its staged
	// changes have no publication path yet. Nothing was published.
	DatabaseUnpublished DatabaseOutcome = "staged_unpublished"
	// DatabaseDiscarded: the program did not finish cleanly, so its staged
	// changes were discarded.
	DatabaseDiscarded DatabaseOutcome = "discarded"
)

// DatabaseSettlement reports staged database changes that were not
// published, or uncommitted write statements discarded when a connection
// closed with an open transaction. Roots counts roots with committed staged
// changes; DiscardedStatements counts uncommitted write statements rolled back.
type DatabaseSettlement struct {
	Outcome             DatabaseOutcome `json:"outcome"`
	Roots               int             `json:"roots"`
	DiscardedStatements int             `json:"discarded_statements,omitempty"`
}

// ErrDatabaseUnpublished keeps a clean program with staged database changes
// from publishing its file changes alone or reading as a success.
var ErrDatabaseUnpublished = errors.New("staged database changes were not published")

// WorkspaceUsage is a value-free record of host work, independent of whether
// Python caught an exception. It contains no identities or guest data.
type WorkspaceUsage struct {
	Requests, Statements, Rows, Partial, Bytes, Refused int
}

// The namespace and exact basenames are supplied by the captured root frame.
// The guest cannot change these bindings by modifying its environment.
func (d Databases) name(public string) string {
	if len(public) < 2 || (public[0] != '$' && public[0] != '@') {
		return ""
	}
	prefix := d.Namespace + "/"
	if !strings.HasPrefix(public[1:], prefix) {
		return ""
	}
	return public[len(prefix)+1:]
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
