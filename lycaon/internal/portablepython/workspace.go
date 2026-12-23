package portablepython

import (
	"context"
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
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
	// Refusal is the typed token a guest exception carries for a refused
	// request. The host's database stop owns its code and facts.
	Refusal func(error) string
}

// protectedOperations are the ordinary file operations the guest reports on a
// namespace path before the host ends the run.
var protectedOperations = []string{"open", "remove", "rename", "copy", "link", "chmod", "mkdir"}

// WorkspaceUsage is a value-free record of host work, independent of whether
// Python caught an exception. It contains no identities or guest data.
type WorkspaceUsage struct {
	Requests, Statements, Rows, Partial, Bytes, Refused int
}

// The namespace and basenames are supplied by the captured root frame, and a
// name resolves as it does for command. The guest cannot change these bindings
// by modifying its environment.
func (d Databases) operand(public string) (string, error) {
	if len(public) < 2 || (public[0] != '$' && public[0] != '@') {
		return "", shell.ErrUnmanagedOperand
	}
	name, ok := strings.CutPrefix(public[1:], d.Namespace+"/")
	if !ok || path.Base(name) != name || name == "." || name == ".." {
		return "", shell.ErrUnmanagedOperand
	}
	for _, entry := range d.Order {
		if workspace.Name(entry).Matches(name) {
			if private := d.Roots[entry]; private != "" {
				return private, nil
			}
		}
	}
	return "", shell.ErrUnknownName
}

type guestBroker struct {
	shell.Broker
	access Databases
}

func (b guestBroker) Open(ctx context.Context, public string, readonly bool) (*shell.Lease, error) {
	operand, err := b.access.operand(public)
	if !readonly || b.access.Validate(ctx) != nil {
		return nil, errWorkspace
	}
	if err != nil {
		return nil, err
	}
	return b.Broker.Open(ctx, operand, true)
}
