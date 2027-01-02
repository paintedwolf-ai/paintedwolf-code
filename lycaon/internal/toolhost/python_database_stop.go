package toolhost

import (
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// PythonChangesStop reports changes of a program that finished cleanly and were
// not all saved, or nil when they were.
func PythonChangesStop(ds *portablepython.DatabaseSettlement, files *pythonruntime.SettlementReport) *toolrejection.ToolReject {
	if ds != nil && (ds.Outcome == portablepython.DatabaseRefused || ds.Outcome == portablepython.DatabaseDiscarded) {
		return refusedDatabasesStop(ds)
	}
	return missingChangesStop("python", programChanges{databases: ds, files: files})
}

// refusedDatabasesStop reports databases that kept what they had. Nothing else
// of the program was saved either.
func refusedDatabasesStop(ds *portablepython.DatabaseSettlement) *toolrejection.ToolReject {
	code, reason, objects := settlementFailureDetail(ds)
	data := map[string]any{
		"tool":                      "python",
		"program_effects_final":     true,
		"program_completed_effects": int64(0),
		"program_uncertain_effects": int64(0),
	}
	if len(objects) > 0 {
		data["database_objects"] = objects
	}
	if code == policycode.CommandDatabaseShapeUnsupported {
		noteDatabaseShape(data, shell.UnsupportedShapeReason(reason))
		return &toolrejection.ToolReject{Code: code, Data: data, NoFallback: true}
	}
	stop := policycode.CommandDatabaseStopped
	if ds.Outcome == portablepython.DatabaseDiscarded {
		data["database_discarded"] = true
	} else {
		stop = classifyRefusedSettlement(data, reason)
	}
	return &toolrejection.ToolReject{Code: stop, Data: data, NoFallback: true}
}

// programChanges is what became of the changes of one program.
type programChanges struct {
	databases *portablepython.DatabaseSettlement
	files     *pythonruntime.SettlementReport
}

type missingChangeBuckets struct {
	conflicted []string
	failed     []string
	replaced   []string
	unmerged   []string
	unresolved []string
	unsaved    []string
	waiting    []string
}

func (b *missingChangeBuckets) empty() bool {
	return len(b.conflicted) == 0 && len(b.failed) == 0 && len(b.replaced) == 0 &&
		len(b.unmerged) == 0 && len(b.unresolved) == 0 && len(b.unsaved) == 0 && len(b.waiting) == 0
}

func sortedCompact(names []string) []string {
	slices.Sort(names)
	return slices.Compact(names)
}

// missingChangesStop names every change that is not saved, by what the agent can
// still do about it, or returns nil when all are.
func missingChangesStop(tool string, programs ...programChanges) *toolrejection.ToolReject {
	var buckets missingChangeBuckets
	var saved, held int64
	for _, program := range programs {
		program.nameMissing(&buckets)
		saved += program.saved()
		held += program.held()
	}
	if buckets.empty() {
		return nil
	}
	data := map[string]any{
		"tool":                      tool,
		"changes_saved":             saved,
		"program_effects_final":     len(buckets.waiting) == 0,
		"program_completed_effects": saved + held,
		"program_uncertain_effects": int64(len(buckets.unresolved)),
	}
	if len(buckets.conflicted) > 0 {
		data["changes_conflicted"] = sortedCompact(buckets.conflicted)
	}
	if len(buckets.failed) > 0 {
		data["changes_failed"] = sortedCompact(buckets.failed)
	}
	if len(buckets.replaced) > 0 {
		data["changes_replaced"] = sortedCompact(buckets.replaced)
	}
	if len(buckets.unmerged) > 0 {
		data["changes_unmerged"] = sortedCompact(buckets.unmerged)
	}
	if len(buckets.unresolved) > 0 {
		data["changes_unresolved"] = sortedCompact(buckets.unresolved)
	}
	if len(buckets.unsaved) > 0 {
		data["changes_unsaved"] = sortedCompact(buckets.unsaved)
	}
	if len(buckets.waiting) > 0 {
		data["changes_waiting"] = sortedCompact(buckets.waiting)
	}
	return &toolrejection.ToolReject{Code: policycode.CommandChangesIncomplete, Data: data, NoFallback: true}
}

func (p programChanges) nameMissing(b *missingChangeBuckets) {
	if p.databases != nil {
		for _, root := range p.databases.RootOutcomes {
			switch root.Outcome {
			case portablepython.DatabaseDecided:
				b.waiting = append(b.waiting, root.Root)
			case portablepython.DatabaseIncomplete:
				b.replaced = append(b.replaced, root.Root)
			case portablepython.DatabasePublished, portablepython.DatabaseRefused, portablepython.DatabaseDiscarded:
			}
		}
	}
	if p.files == nil {
		return
	}
	for _, target := range p.files.Waiting {
		b.waiting = append(b.waiting, target.RelPath)
	}
	for _, failed := range p.files.Failed {
		switch failed.Reason {
		case pythonruntime.FileChangeConflict:
			b.conflicted = append(b.conflicted, failed.Target.RelPath)
		case pythonruntime.FileChangeUnmerged:
			b.unmerged = append(b.unmerged, failed.Target.RelPath)
		case pythonruntime.FileChangeUnsaved:
			b.unsaved = append(b.unsaved, failed.Target.RelPath)
		case pythonruntime.FileChangeUnresolved:
			b.unresolved = append(b.unresolved, failed.Target.RelPath)
		case pythonruntime.FileChangeRefused, pythonruntime.FileChangeDependent, pythonruntime.FileChangeStopped, pythonruntime.FileChangeFailed:
			b.failed = append(b.failed, failed.Target.RelPath)
		}
	}
	if p.files.PartialFailure != nil {
		// The settlement ended before it changed anything.
		for _, target := range p.files.Discarded {
			b.failed = append(b.failed, target.RelPath)
		}
	}
}

// saved counts the databases and files that the program changed.
func (p programChanges) saved() int64 { return int64(len(p.names())) }

// names lists what was saved.
func (p programChanges) names() []string {
	names := p.savedDatabases()
	if p.files != nil {
		for _, change := range p.files.Published {
			names = append(names, change.Target.RelPath)
		}
	}
	return names
}

func (p programChanges) savedDatabases() (names []string) {
	if p.databases == nil {
		return nil
	}
	for _, root := range p.databases.RootOutcomes {
		if root.Outcome == portablepython.DatabasePublished {
			names = append(names, root.Root)
		}
	}
	return names
}

// unresolved counts the files whose change may or may not have been made.
func (p programChanges) unresolved() int64 { return p.failed(pythonruntime.FileChangeUnresolved) }

// held counts the changes that an open document has and its file does not.
func (p programChanges) held() int64 {
	return p.failed(pythonruntime.FileChangeUnmerged, pythonruntime.FileChangeUnsaved)
}

func (p programChanges) failed(reasons ...pythonruntime.FileChangeFailure) (n int64) {
	if p.files == nil {
		return 0
	}
	for _, failed := range p.files.Failed {
		if slices.Contains(reasons, failed.Reason) {
			n++
		}
	}
	return n
}

func settlementFailureDetail(ds *portablepython.DatabaseSettlement) (code policycode.Code, reason string, objects []string) {
	code = ds.Code
	reason = ds.Reason
	if len(ds.Objects) > 0 {
		objects = slices.Clone(ds.Objects)
	}
	for _, ro := range ds.RootOutcomes {
		if code.IsZero() && !ro.Code.IsZero() {
			code = ro.Code
		}
		if reason == "" && ro.Reason != "" {
			reason = ro.Reason
		}
		if len(objects) == 0 && len(ro.Objects) > 0 {
			objects = slices.Clone(ro.Objects)
		}
	}
	return code, reason, objects
}

// classifyRefusedSettlement records the refusal's typed cause and returns the
// code for it. The codes agree with DatabaseStop for the same shell kind.
func classifyRefusedSettlement(data map[string]any, reason string) policycode.Code {
	switch reason {
	case "stale_generation", "schema_changed", portablepython.DatabaseReplacedReason, "changeset_conflict", portablepython.FileConflictReason:
		data["database_conflict"] = true
		return policycode.CommandDatabaseStopped
	case portablepython.FileChangeRefusedReason:
		reason = string(shell.Admission)
	}
	stop := projectpaths.DatabaseStop(shell.ErrorKind(reason), nil, shell.Result{})
	for k, v := range stop.Data {
		if _, exists := data[k]; !exists {
			data[k] = v
		}
	}
	return stop.Code
}

func noteDatabaseShape(data map[string]any, reason shell.UnsupportedShapeReason) {
	switch reason {
	case shell.ShapeWithoutRowIDSchemaChange:
		data["database_shape_without_rowid"] = true
	case shell.ShapeNullableKey:
		data["database_shape_nullable_key"] = true
	}
}
