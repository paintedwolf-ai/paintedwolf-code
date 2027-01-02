package toolhost

import (
	"context"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/guidance"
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
		grant := portablepython.Databases{
			Refusal:       databaseGuestRefusal,
			RefusalDetail: databaseGuestRefusalDetail(b, tc, f),
		}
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
	grant.Budget = budget
	grant.Broker = broker
	grant.OperationID = execution
	writes := recordrelations.WriteContextForegroundPython
	if commandprogram.InBackgroundJob(ctx) {
		writes = recordrelations.WriteContextBackgroundJob
	}
	grant.RecordRequests = tc.Host.RecordRequests.In(writes)
	grant.ToolCallID = tc.Identity.ToolCallID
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

// databaseGuestRefusalDetail builds the exact same structured refusal as
// sqlite3 and renders it through the invocation's single refusal renderer.
func databaseGuestRefusalDetail(boundary *sandbox.Boundary, tc tools.ToolContext, frame *workspace.Frame) func(context.Context, string, shell.Result, error) portablepython.DatabaseRefusal {
	return func(ctx context.Context, rootName string, result shell.Result, err error) portablepython.DatabaseRefusal {
		reason := shell.Kind(err)
		var opened *workspace.Entry
		if frame != nil && rootName != "" {
			if entry, lookupErr := frame.Lookup(rootName); lookupErr == nil {
				opened = &entry
			}
		}
		stop := databaseStopForError(tc, boundary, frame, opened, reason, err, result, true)
		text := renderDatabaseGuestRefusal(ctx, tc, stop, result, reason)
		return portablepython.DatabaseRefusal{
			Code:      stop.Code.String(),
			Text:      text,
			Reject:    stop,
			Uncertain: reason == shell.Uncertain,
		}
	}
}

// renderDatabaseGuestRefusal renders stop through the invocation's single
// refusal renderer so Python receives the same rendered refusal as the shell.
func renderDatabaseGuestRefusal(ctx context.Context, tc tools.ToolContext, stop *toolrejection.ToolReject, result shell.Result, reason shell.ErrorKind) string {
	if stop == nil {
		return ""
	}
	renderStop := stop.Clone()
	renderStop.Data["tool"] = toolcontract.ToolPython
	renderStop.Data["command_execution"] = string(toolcontract.CommandExecutionObserved)
	renderStop.Data["program_executed_children"] = int64(1)
	renderStop.Data["program_completed_effects"] = int64(result.Confirmed())
	if reason == shell.Uncertain {
		renderStop.Data["program_uncertain_effects"] = int64(1)
	} else {
		renderStop.Data["program_uncertain_effects"] = int64(0)
	}
	var rendered error
	if tc.Effects.RenderRefusal != nil {
		rendered = tc.Effects.RenderRefusal(ctx, renderStop)
	} else {
		var formatter *guidance.StaticRejectFormatter
		if cfg, err := guidance.LoadHintConfigStock(); err == nil && cfg != nil {
			formatter = guidance.NewStaticRejectFormatter(cfg)
		}
		rendered = toolrejection.RenderRejectBlock(ctx, renderStop.Code, renderStop.Data, renderStop, formatter)
	}
	if ref, ok := guidance.RefusalFromError(rendered); ok && ref != nil && ref.Body != "" {
		return ref.Body
	}
	if rendered != nil {
		return rendered.Error()
	}
	return stop.Code.String()
}

// databaseGuestRefusal is the fallback guest refusal when no invocation frame
// or renderer is wired.
func databaseGuestRefusal(err error) (code, text string) {
	stop := projectpaths.DatabaseStop(shell.Kind(err), err, shell.Result{})
	return stop.Code.String(), renderDatabaseGuestRefusal(context.Background(), tools.ToolContext{}, stop, shell.Result{}, shell.Kind(err))
}

// pythonRecordsStop builds the same DatabaseStop and live DatabaseRecovery
// payload for a Portable Python records refusal as the sqlite3 command route.
func pythonRecordsStop(tc tools.ToolContext, boundary *sandbox.Boundary, reason shell.ErrorKind, err error) *toolrejection.ToolReject {
	var opened *workspace.Entry
	if tc.Host.Databases != nil {
		if rec, lookupErr := tc.Host.Databases.Lookup(recordrelations.RecordsName); lookupErr == nil {
			opened = &rec
		}
	}
	return databaseStopForError(tc, boundary, tc.Host.Databases, opened, reason, err, shell.Result{Status: 1}, true)
}
