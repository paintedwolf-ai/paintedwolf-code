package toolhost

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/recordrelations"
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
	f := tc.Host.Databases
	reach := toolreach.FromContext(ctx)
	if f == nil || !reach.ProgramMode(toolcontract.SessionDatabaseCommand(), "query") || reach.Status("command") != toolreach.Callable {
		return nil
	}
	if initiatingTool != "python" || reach.Status("python") != toolreach.Callable || !projectpaths.WorkspaceImportAvailable(ctx, tc, b) {
		return nil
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
			return workspace.ErrUnavailable
		}
		return f.Guard(ctx, keys, func() error { return nil })
	}
	return func(ctx context.Context, execution string) (portablepython.Databases, error) {
		var none portablepython.Databases
		if err := validate(ctx); err != nil {
			return none, err
		}
		limits, err := toolcontract.CatalogProgramMemoryLimits()
		if err != nil {
			return none, err
		}
		mem, err := toolcontract.NewProgramMemory(limits)
		if err != nil {
			return none, err
		}
		parser := sourceparse.New()
		budget := projectpaths.DatabaseBudget{Memory: mem}
		broker, err := databaseBroker(ctx, tc, b, sourcecatalog.Process(), mem, f, parser, budget, execution, false)
		if err != nil {
			return none, err
		}
		writes := recordrelations.WriteContextForegroundPython
		if commandprogram.InBackgroundJob(ctx) {
			writes = recordrelations.WriteContextBackgroundJob
		}
		return portablepython.Databases{
			Namespace:      f.Namespace(),
			Roots:          bindings,
			Order:          order,
			Budget:         budget,
			Broker:         broker,
			Validate:       validate,
			Refusal:        databaseGuestRefusal,
			RefusalCode:    databaseGuestRefusalCode,
			OperationID:    execution,
			RecordRequests: tc.Host.RecordRequests.In(writes),
			ToolCallID:     tc.Identity.ToolCallID,
		}, nil
	}
}

func databaseGuestRefusalCode(err error) string {
	return databaseGuestStop(err).Code.String()
}

func databaseGuestStop(err error) *toolrejection.ToolReject {
	kind := shell.Kind(err)
	if errors.Is(err, workspace.ErrUnavailable) || errors.Is(err, workspace.ErrStale) {
		kind = shell.Stale
	}
	return DatabaseStop(kind, err, shell.Result{})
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
	stop := DatabaseStop(reason, err, shell.Result{Status: 1})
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
