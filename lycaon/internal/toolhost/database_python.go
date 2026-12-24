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

// hasMatchedDatabaseRoot reports whether at least one workspace root in roots
// is bound in f. Source-graph Python help is only rendered when a workspace
// root is bound, never against a records-only mount.
func hasMatchedDatabaseRoot(f *workspace.Frame, roots []pythondocuments.HostRootConfig) bool {
	if f == nil || len(roots) == 0 {
		return false
	}
	for _, entry := range f.Entries() {
		for _, root := range roots {
			if entry.RootID() == root.ID && entry.Name != "" {
				if _, err := f.Lookup(entry.Name); err == nil {
					return true
				}
			}
		}
	}
	return false
}

// Only the intersection of the Python workspace and the managed database
// snapshot is visible. A raw broker is never copied to the guest.
func pythonDatabases(ctx context.Context, b *sandbox.Boundary, tc tools.ToolContext, roots []pythondocuments.HostRootConfig, initiatingTool string) func(context.Context, string) (portablepython.Databases, error) {
	f, fault := tc.Host.Databases, tc.Host.DatabaseFault
	reach := toolreach.FromContext(ctx)
	if f == nil && fault == nil || !reach.ProgramMode(toolcontract.SessionDatabaseCommand(), "query") || reach.Status("command") != toolreach.Callable {
		return nil
	}
	if initiatingTool != "python" || reach.Status("python") != toolreach.Callable || !projectpaths.WorkspaceImportAvailable(ctx, tc, b) {
		return nil
	}
	refused := func(err error) (portablepython.Databases, error) {
		budget, budgetErr := databaseMemory()
		return portablepython.Databases{Namespace: guestNamespace(tc), Fault: err, Budget: budget, Refusal: databaseGuestRefusal, RefusalCode: databaseGuestRefusalCode}, budgetErr
	}
	if fault != nil {
		return func(context.Context, string) (portablepython.Databases, error) { return refused(fault) }
	}
	bindings := map[string]string{}
	var keys, order []string
	for _, entry := range f.Entries() {
		for _, root := range roots {
			if entry.RootID() != root.ID || entry.Name == "" {
				continue
			}
			if _, err := f.Lookup(entry.Name); err != nil {
				continue
			}
			if bindings[entry.Name] != "" {
				return nil
			}
			bindings[entry.Name] = filepath.Join(projectpaths.DatabaseDir(tc), entry.Name)
			keys = append(keys, entry.Key)
			order = append(order, entry.Name)
		}
	}
	// Admit the read-only records mount alongside workspace-matched roots (and
	// in no-root sessions) without widening writable authority.
	if rec, err := f.Lookup(workspace.RecordsName); err == nil && rec.Records() && rec.Name != "" {
		if bindings[rec.Name] != "" {
			return nil
		}
		bindings[rec.Name] = filepath.Join(projectpaths.DatabaseDir(tc), rec.Name)
		keys = append(keys, rec.Key)
		order = append(order, rec.Name)
	}
	if len(keys) == 0 {
		return nil
	}
	validate := func(ctx context.Context) error {
		if !b.DatabasePythonAllowed(ctx, tc.Identity.SessionID, tc.ProfileID()) {
			return workspace.ErrStale
		}
		return f.Guard(ctx, keys, func() error { return nil })
	}
	return func(ctx context.Context, execution string) (portablepython.Databases, error) {
		var none portablepython.Databases
		if err := validate(ctx); err != nil {
			return refused(err)
		}
		budget, err := databaseMemory()
		if err != nil {
			return none, err
		}
		parser := sourceparse.New()
		broker, err := databaseBroker(ctx, tc, b, sourcecatalog.Process(), budget.Memory, f, parser, budget, execution, false)
		if err != nil {
			return none, err
		}
		return portablepython.Databases{Namespace: f.Namespace(), Roots: bindings, Order: order, Budget: budget, Broker: broker, Validate: validate, Refusal: databaseGuestRefusal, RefusalCode: databaseGuestRefusalCode}, nil
	}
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

// guestNamespace names the databases for a run that cannot open them. Without
// a frame it is the name a new chat with these folders gets.
func guestNamespace(tc tools.ToolContext) string {
	if tc.Host.Databases != nil {
		return tc.Host.Databases.Namespace()
	}
	var folders workspace.Inventory
	for _, root := range tc.Source.Roots {
		folders.Roots = append(folders.Roots, workspace.Root{ID: root.ID, Label: root.Label, Variable: root.Variable})
	}
	return folders.AvailableNamespace()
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
