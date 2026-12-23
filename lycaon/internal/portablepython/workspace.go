package portablepython

import (
	"context"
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
	// RefusalCode optionally returns the structured host refusal code carried
	// alongside Refusal on the guest exception.
	RefusalCode func(error) string
	// CopyState optionally shares invocation copy-refusal and untrusted state
	// with the host caller; when nil, workspaceSession creates a fresh one.
	CopyState *shell.CopyState
	// OperationID binds durable request commits across connections of this
	// Python invocation.
	OperationID string
	// RecordRequests makes record relations writable for this run. Nil leaves
	// them read-only.
	RecordRequests *shell.RecordRequestHost
	ToolCallID     string
}

func (d Databases) writableRecordsEnabled() bool {
	return d.RecordRequests != nil && d.RecordRequests.Store != nil && len(d.RecordRequests.WritableRecords) > 0
}

func (d Databases) isRecordsPublicPath(public string) bool {
	if len(public) < 2 || (public[0] != '$' && public[0] != '@') {
		return false
	}
	prefix := d.Namespace + "/"
	if !strings.HasPrefix(public[1:], prefix) {
		return false
	}
	name := public[len(prefix)+1:]
	return workspace.Name(workspace.RecordsName).Matches(name)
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
func (d Databases) operand(public string) string {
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
			return d.Roots[entry]
		}
	}
	return ""
}

type guestBroker struct {
	shell.Broker
	access Databases
}

func (b guestBroker) Open(ctx context.Context, public string, readonly bool) (*shell.Lease, error) {
	operand := b.access.operand(public)
	allowWritableRecords := !readonly && b.access.writableRecordsEnabled() && b.access.isRecordsPublicPath(public)
	if (!readonly && !allowWritableRecords) || b.access.Validate(ctx) != nil {
		return nil, errWorkspace
	}
	if operand == "" {
		// A name outside the view is unknown on every route.
		return nil, shell.ErrUnknownName
	}
	return b.Broker.Open(ctx, operand, !allowWritableRecords)
}
