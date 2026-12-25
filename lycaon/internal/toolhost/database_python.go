package toolhost

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// databaseHelp describes how to query the project of one folder's database, for
// as long as this chat may open it. The records alone have no such help.
func databaseHelp(f *workspace.Frame) func(context.Context, string, string) (string, error) {
	return func(ctx context.Context, namespace, basename string) (string, error) {
		entry, err := f.Lookup(basename)
		if err != nil || entry.Records() || f.Authorize(ctx, entry.Key) != nil {
			return "", ctx.Err()
		}
		return renderWorkspaceHelp(ctx, namespace, basename)
	}
}

// Only the intersection of the Python workspace and the managed database
// snapshot is visible. A raw broker is never copied to the guest. Whatever
// fails is an answer to the run's requests, so that a program never takes a
// failed read for a missing file.
func pythonDatabases(ctx context.Context, b *sandbox.Boundary, tc tools.ToolContext, roots []pythondocuments.HostRootConfig, initiatingTool string) func(context.Context, string) portablepython.Databases {
	f := tc.Host.Databases
	reach := toolreach.FromContext(ctx)
	if f == nil && tc.Host.DatabaseFault == nil || !reach.ProgramMode(toolcontract.SessionDatabaseCommand(), "query") || reach.Status("command") != toolreach.Callable {
		return nil
	}
	if initiatingTool != "python" || reach.Status("python") != toolreach.Callable || !projectpaths.WorkspaceImportAvailable(ctx, tc, b) {
		return nil
	}
	return func(ctx context.Context, execution string) portablepython.Databases {
		grant := portablepython.Databases{Refusal: databaseGuestRefusal, RefusalCode: databaseGuestRefusalCode}
		if f == nil {
			grant.Fault = tc.Host.DatabaseFault
			return grant
		}
		grant.Namespace = f.Namespace()
		grant.Fault = grantDatabases(ctx, b, tc, roots, execution, &grant)
		return grant
	}
}

// grantDatabases names the databases one run may open. Each is checked when
// the run opens or reads it, so a folder that cannot be checked or is being
// moved closes only its own database.
func grantDatabases(ctx context.Context, b *sandbox.Boundary, tc tools.ToolContext, roots []pythondocuments.HostRootConfig, execution string, grant *portablepython.Databases) error {
	f := tc.Host.Databases
	records, err := f.Lookup(workspace.RecordsName)
	if err != nil {
		return err
	}
	grant.Roots = map[string]string{}
	admit := func(entry workspace.Entry) {
		grant.Roots[entry.Name] = filepath.Join(projectpaths.DatabaseDir(tc), entry.Name)
		grant.Order = append(grant.Order, entry.Name)
	}
	for _, entry := range f.Entries() {
		if slices.ContainsFunc(roots, func(root pythondocuments.HostRootConfig) bool { return root.ID == entry.RootID() }) {
			admit(entry)
		}
	}
	// The records need no folder and never widen what may be written.
	admit(records)
	grant.Validate = func(ctx context.Context) error {
		if !b.DatabasePythonAllowed(ctx, tc.Identity.SessionID, tc.ProfileID()) {
			return workspace.ErrStale
		}
		return f.Guard(ctx, []string{records.Key}, func() error { return nil })
	}
	if err := grant.Validate(ctx); err != nil {
		return err
	}
	budget, err := databaseMemory()
	if err != nil {
		return workspace.Unreadable(err)
	}
	grant.Budget = budget
	grant.Broker, err = databaseBroker(ctx, tc, b, sourcecatalog.Process(), budget.Memory, f, sourceparse.New(), budget, execution, false)
	return err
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

func databaseGuestRefusalCode(err error) string {
	return databaseGuestStop(err).Code.String()
}

func databaseGuestStop(err error) *toolrejection.ToolReject {
	return projectpaths.DatabaseStop(shell.Kind(err), err, shell.Result{})
}

// databaseGuestRefusal is the token a guest exception carries: the database
// stop's code and its classification facts, never a bare kind word.
func databaseGuestRefusal(err error) string {
	stop := databaseGuestStop(err)
	var flags []string
	for key, value := range stop.Data {
		if value == true {
			flags = append(flags, key)
		}
	}
	if len(flags) == 0 {
		return stop.Code.String()
	}
	slices.Sort(flags)
	return stop.Code.String() + ": " + strings.Join(flags, " ")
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
