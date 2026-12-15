package portablepython

import (
	"context"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Databases is an invocation-frozen view. Order contains authorized database
// names. Roots maps them to private operands never exposed in guest responses.
type Databases struct {
	Namespace string
	Order     []string
	Roots     map[string]string
	Broker    shell.Broker
	Budget    relation.Budget
	Validate  func(context.Context) error
}

// WorkspaceUsage is a value-free record of host work, independent of whether
// Python caught an exception. It contains no identities or guest data.
type WorkspaceUsage struct {
	Requests, Statements, Rows, Partial, Bytes, Refused int
}

// The namespace and exact basenames are supplied by the captured root frame.
// The guest cannot change these bindings by modifying its environment.
var databaseVariable = regexp.MustCompile("^db(_[0-9]+)?$")

func (d Databases) operand(public string) string {
	if len(public) < 2 || (public[0] != '$' && public[0] != '@') {
		return ""
	}
	prefix := d.Namespace + "/"
	if !strings.HasPrefix(public[1:], prefix) {
		return ""
	}
	return d.Roots[public[len(prefix)+1:]]
}

type guestBroker struct {
	shell.Broker
	access Databases
}

func (b guestBroker) Open(ctx context.Context, public string, readonly bool) (*shell.Lease, error) {
	operand := b.access.operand(public)
	if !readonly || operand == "" || b.access.Validate(ctx) != nil {
		return nil, errWorkspace
	}
	return b.Broker.Open(ctx, operand, true)
}
