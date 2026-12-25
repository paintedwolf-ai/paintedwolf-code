package toolhost

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"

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
// snapshot is visible. A raw broker is never copied to the guest. Python
// stages writes only where both its own write access and the command's
// database write authority hold.
func pythonDatabases(ctx context.Context, b *sandbox.Boundary, tc tools.ToolContext, roots []pythondocuments.HostRootConfig, initiatingTool string, pythonWrites bool) func(context.Context, string) (portablepython.Databases, error) {
	f := tc.Host.Databases
	reach := toolreach.FromContext(ctx)
	if f == nil && tc.Host.DatabasesUnread == nil || !reach.ProgramMode(toolcontract.SessionDatabaseCommand(), "query") || reach.Status("command") != toolreach.Callable {
		return nil
	}
	if initiatingTool != "python" || reach.Status("python") != toolreach.Callable || !projectpaths.WorkspaceImportAvailable(ctx, tc, b) {
		return nil
	}
	if f == nil {
		return func(context.Context, string) (portablepython.Databases, error) {
			return portablepython.Databases{}, tc.Host.DatabasesUnread
		}
	}
	write := pythonWrites && databaseWrites(ctx, b, tc)
	bindings := map[string]string{}
	writable := map[string]bool{}
	entries := map[string]workspace.Entry{}
	keys := map[string]string{}
	var order []string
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
			entries[entry.Name] = entry
			if write && !entry.ReadOnly() {
				writable[entry.Name] = true
			}
			keys[entry.Name] = entry.Key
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
		keys[rec.Name] = rec.Key
		order = append(order, rec.Name)
	}
	if len(keys) == 0 {
		return nil
	}
	validate := func(ctx context.Context, used ...string) error {
		if !b.DatabasePythonAllowed(ctx, tc.Identity.SessionID, tc.ProfileID()) {
			return workspace.ErrUnavailable
		}
		consumed := make([]string, 0, len(used))
		for _, name := range used {
			consumed = append(consumed, keys[name])
		}
		if len(consumed) == 0 {
			return ctx.Err()
		}
		return f.Guard(ctx, consumed, func() error { return nil })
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
		broker, err := databaseBroker(ctx, tc, b, sourcecatalog.Process(), mem, f, parser, budget, execution, write)
		if err != nil {
			return none, err
		}
		gate := f.StagedGate("python")
		admitWrite := func(ctx context.Context, rootName string, w shell.Write) error {
			entry, ok := entries[rootName]
			if !write || !ok || !writable[rootName] || w.RootID != entry.Key || w.Digest == "" {
				return workspace.ErrUnavailable
			}
			if err := validate(ctx, rootName); err != nil {
				return err
			}
			return gate.Admit(ctx, entry, w)
		}
		revisions := native.ExecutionRevisions{Boundary: b, Memory: mem}
		previews := map[string]shell.Previews{}
		var closers []*workspace.Reviews
		for rootName, entry := range entries {
			rev, revErr := databaseReviews(tc, entry, broker, revisions, writable[rootName], "python")
			if revErr != nil {
				for _, c := range closers {
					c.Close()
				}
				return none, revErr
			}
			closers = append(closers, rev)
			previews[rootName] = rev
		}
		origin := relation.Origin{
			SessionID:  tc.Identity.SessionID,
			Agent:      tc.Identity.Agent,
			Turn:       tc.Identity.UserTurn,
			MessageID:  tc.Identity.MessageID,
			ToolCallID: tc.Identity.ToolCallID,
		}
		return portablepython.Databases{
			Namespace:   f.Namespace(),
			Roots:       bindings,
			Order:       order,
			Writable:    writable,
			Budget:      budget,
			Broker:      broker,
			Validate:    validate,
			Origin:      origin,
			OperationID: execution,
			Previews:    previews,
			Close: func() {
				for _, c := range closers {
					c.Close()
				}
			},
			AdmitWrite:       admitWrite,
			RestoreApprovals: gate.Restore,
			Refusal:          databaseGuestRefusal,
			RefusalCode:      databaseGuestRefusalCode,
		}, nil
	}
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
