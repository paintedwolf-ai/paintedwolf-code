package toolhost

import (
	"context"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// databaseHelp describes how to query the project of one folder's database, for
// as long as this chat may open it. The records alone have no such help.
func databaseHelp(f *workspace.Frame) func(context.Context, string, string, bool) (string, error) {
	return func(ctx context.Context, namespace, basename string, writable bool) (string, error) {
		entry, err := f.Lookup(basename)
		if err != nil || entry.Records() || f.Authorize(ctx, entry.Key) != nil {
			return "", ctx.Err()
		}
		return renderWorkspaceHelp(ctx, namespace, basename, writable)
	}
}

// Only the intersection of the Python workspace and the managed database
// snapshot is visible. A raw broker is never copied to the guest. Python
// stages writes only where both its own write access and the command's
// database write authority hold. Whatever fails is an answer to the run's
// requests, so that a program never takes a failed read for a missing file.
func pythonDatabases(ctx context.Context, b *sandbox.Boundary, tc tools.ToolContext, roots []pythondocuments.HostRootConfig, initiatingTool string, pythonWrites bool) func(context.Context, string) portablepython.Databases {
	f := tc.Host.Databases
	reach := toolreach.FromContext(ctx)
	if f == nil && tc.Host.DatabaseFault == nil || !reach.ProgramMode(toolcontract.SessionDatabaseCommand(), "query") || reach.Status("command") != toolreach.Callable {
		return nil
	}
	if initiatingTool != "python" || reach.Status("python") != toolreach.Callable || !projectpaths.WorkspaceImportAvailable(ctx, tc, b) {
		return nil
	}
	write := pythonWrites && databaseWrites(ctx, b, tc)
	return func(ctx context.Context, execution string) portablepython.Databases {
		grant := portablepython.Databases{Refusal: databaseGuestRefusal}
		if f == nil {
			grant.Fault = tc.Host.DatabaseFault
			return grant
		}
		grant.Namespace = f.Namespace()
		grant.Fault = grantDatabases(ctx, b, tc, roots, execution, write, &grant)
		return grant
	}
}

// grantDatabases names the databases one run may open. Each is checked when
// the run opens or reads it, so one that is closed does not close the others.
func grantDatabases(ctx context.Context, b *sandbox.Boundary, tc tools.ToolContext, roots []pythondocuments.HostRootConfig, execution string, write bool, grant *portablepython.Databases) error {
	f := tc.Host.Databases
	records, err := f.Lookup(workspace.RecordsName)
	if err != nil {
		return err
	}
	grant.Roots = map[string]string{}
	grant.Writable = map[string]bool{}
	entries := map[string]workspace.Entry{}
	keys := map[string]string{}
	admit := func(entry workspace.Entry) {
		grant.Roots[entry.Name] = filepath.Join(projectpaths.DatabaseDir(tc), entry.Name)
		grant.Order = append(grant.Order, entry.Name)
		keys[entry.Name] = entry.Key
	}
	for _, entry := range f.Entries() {
		// The caller's reach into a folder that cannot be checked is not known.
		// Its database says so when it is opened.
		if entry.Unread() || slices.ContainsFunc(roots, func(root pythondocuments.HostRootConfig) bool { return root.ID == entry.RootID() }) {
			admit(entry)
			entries[entry.Name] = entry
			if write && !entry.ReadOnly() && !entry.Unread() {
				grant.Writable[entry.Name] = true
			}
		}
	}
	// The records need no folder and never widen what may be written.
	admit(records)
	grant.Validate = func(ctx context.Context, used ...string) error {
		if !b.DatabasePythonAllowed(ctx, tc.Identity.SessionID, tc.ProfileID()) {
			return workspace.ErrStale
		}
		consumed := make([]string, 0, len(used))
		for _, name := range used {
			key := keys[name]
			if key == "" {
				return workspace.ErrUnavailable
			}
			consumed = append(consumed, key)
		}
		if len(consumed) == 0 {
			consumed = []string{records.Key}
		}
		return f.Guard(ctx, consumed, func() error { return nil })
	}
	if err := grant.Validate(ctx); err != nil {
		return err
	}
	budget, err := databaseMemory()
	if err != nil {
		return workspace.Unreadable(err)
	}
	parser := sourceparse.New()
	catalog := sourcecatalog.Process()
	broker, err := databaseBroker(ctx, tc, b, catalog, budget.Memory, f, parser, budget, execution, write)
	if err != nil {
		return err
	}
	gate := f.StagedGate("python")
	admitWrite := func(ctx context.Context, rootName string, w shell.Write) error {
		entry, ok := entries[rootName]
		if !write || !ok || !grant.Writable[rootName] || w.RootID != entry.Key || w.Digest == "" {
			return workspace.ErrUnavailable
		}
		if err := grant.Validate(ctx, rootName); err != nil {
			return err
		}
		return gate.Admit(ctx, entry, w)
	}
	read := func(ctx context.Context, snapshot string) (shell.Broker, error) {
		if snapshot == execution {
			return broker, nil
		}
		return sourceBroker(ctx, tc, b, catalog, budget.Memory, f, parser, budget, snapshot, false)
	}
	revisions := native.ExecutionRevisions{Boundary: b, Memory: budget.Memory}
	previews := map[string]shell.Previews{}
	var closers []*workspace.Reviews
	for rootName, entry := range entries {
		if entry.Unread() {
			continue
		}
		rev, revErr := databaseReviews(tc, entry, read, revisions, grant.Writable[rootName], "python")
		if revErr != nil {
			for _, c := range closers {
				c.Close()
			}
			return revErr
		}
		closers = append(closers, rev)
		previews[rootName] = rev
	}
	grant.Budget = budget
	grant.Broker = broker
	grant.Origin = relation.Origin{
		SessionID:  tc.Identity.SessionID,
		Agent:      tc.Identity.Agent,
		Turn:       tc.Identity.UserTurn,
		MessageID:  tc.Identity.MessageID,
		ToolCallID: tc.Identity.ToolCallID,
	}
	grant.OperationID = execution
	grant.Previews = previews
	grant.Close = func() {
		for _, c := range closers {
			c.Close()
		}
	}
	grant.AdmitWrite = admitWrite
	grant.RestoreApprovals = gate.Restore
	return nil
}

// databaseWrites is the command's session database write authority: never
// in Ask mode or a read-only source, and only under a profile that allows mutation.
func databaseWrites(ctx context.Context, b *sandbox.Boundary, tc tools.ToolContext) bool {
	if tc.Source.AskMode || tc.Source.ReadOnly {
		return false
	}
	effects, err := b.CommandEffects(ctx, tc.ProfileID())
	if err != nil {
		return false
	}
	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	return err == nil && effects.Allows(mutation)
}

// databaseMemory is the memory one run's database work shares.
func databaseMemory() (projectpaths.DatabaseBudget, error) {
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return projectpaths.DatabaseBudget{}, err
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	return projectpaths.DatabaseBudget{Memory: memory}, err
}

// databaseGuestRefusal is what a guest exception carries: the database stop's
// code, and as text that code with the reason where its policy explains one.
func databaseGuestRefusal(err error) (code, text string) {
	stop := projectpaths.DatabaseStop(shell.Kind(err), err, shell.Result{})
	code = stop.Code.String()
	if reason, ok := stop.Data["database_reason"].(string); ok {
		return code, code + ": " + reason
	}
	return code, code
}

// pythonRecordsStop builds the same DatabaseStop and live DatabaseRecovery
// payload for a Portable Python records refusal as the sqlite3 command route.
func pythonRecordsStop(tc tools.ToolContext, boundary *sandbox.Boundary, reason shell.ErrorKind, err error) *toolrejection.ToolReject {
	stop := projectpaths.DatabaseStop(reason, err, shell.Result{Status: 1})
	if relation, ok := shell.RecoveryTarget(reason, err); ok {
		var entry *workspace.Entry
		if tc.Host.Databases != nil {
			if rec, lookupErr := tc.Host.Databases.Lookup(workspace.RecordsName); lookupErr == nil {
				entry = &rec
			}
		}
		stop.DatabaseRecovery = projectpaths.DatabaseRecovery(tc, boundary, entry, relation)
	}
	return stop
}
