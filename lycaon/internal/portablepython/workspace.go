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
// Validate checks the caller; the broker checks each database that is used.
type Databases struct {
	Namespace string
	Order     []string
	Roots     map[string]string
	Broker    shell.Broker
	Budget    relation.Budget
	Validate  func(context.Context) error
	// Fault is why the databases could not be opened. Every request then gets
	// this refusal. If the host could not read the namespace either, the run
	// has every form of its name.
	Fault error
	// Refusal returns the host code and the text a guest exception carries for
	// a refused request. The host's database stop owns both.
	Refusal func(error) (code, text string)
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
func (d Databases) operand(public string) (string, error) {
	entry, err := d.entry(public)
	if err != nil {
		return "", err
	}
	if private := d.Roots[entry]; private != "" {
		return private, nil
	}
	return "", shell.ErrUnknownName
}

type guestBroker struct {
	shell.Broker
	access Databases
}

func (b guestBroker) Open(ctx context.Context, public string, readonly bool) (*shell.Lease, error) {
	allowWritableRecords := !readonly && b.access.RecordRequests.AdmitsWrites() && b.access.isRecordsPublicPath(public)
	if !readonly && !allowWritableRecords {
		return nil, errWorkspace
	}
	if err := b.access.Validate(ctx); err != nil {
		return nil, err
	}
	operand, err := b.access.operand(public)
	if err != nil {
		return nil, err
	}
	return b.Broker.Open(ctx, operand, !allowWritableRecords)
}
