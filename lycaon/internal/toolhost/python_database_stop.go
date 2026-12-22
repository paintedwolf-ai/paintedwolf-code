package toolhost

import (
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// PythonDatabaseSettlementStop converts a non-published staged database
// settlement outcome into a typed OAR rejection. Confirmed database commits,
// published files, pending outbox entries, discarded staging, and uncertain
// effects are derived strictly from their respective typed facts.
func PythonDatabaseSettlementStop(ds *portablepython.DatabaseSettlement, fileReport *pythonruntime.SettlementReport) *toolrejection.ToolReject {
	if ds == nil {
		return nil
	}
	switch ds.Outcome {
	case "", portablepython.DatabasePublished, portablepython.DatabaseOverlayPending, portablepython.DatabaseCommitting:
		return nil
	}
	code, reason, objects := settlementFailureDetail(ds)
	committedDB := committedDatabaseRoots(ds)
	publishedFiles := publishedFileEffects(fileReport)
	uncertain := ds.Outcome == portablepython.DatabaseInterrupted
	uncertainEffects := int64(0)
	if uncertain {
		uncertainEffects = 1
	}
	data := map[string]any{
		"tool":                      "python",
		"database_commits":          int64(committedDB),
		"database_published_files":  int64(publishedFiles),
		"program_effects_final":     !uncertain,
		"program_completed_effects": int64(committedDB + publishedFiles),
		"program_uncertain_effects": uncertainEffects,
	}
	if len(objects) > 0 {
		data["database_objects"] = objects
	}
	if len(ds.CommittedSteps) > 0 {
		data["database_committed_steps"] = slices.Clone(ds.CommittedSteps)
	}
	if ds.OverlayPending {
		data["database_overlay_pending"] = true
	}
	if ds.RestoreAvailable {
		data["database_restore_available"] = true
	}
	hasConfirmedOrUncertain := committedDB > 0 ||
		publishedFiles > 0 ||
		ds.OverlayPending ||
		ds.RestoreAvailable ||
		ds.Outcome == portablepython.DatabasePartialSettlement ||
		uncertain
	if code == shell.CodeShapeUnsupported {
		data["database_shape_reason"] = reason
		if !hasConfirmedOrUncertain {
			return &toolrejection.ToolReject{Code: shell.CodeShapeUnsupported, Data: data, NoFallback: true}
		}
	}
	data["database_kind"] = settlementKind(ds, reason)
	switch ds.Outcome {
	case portablepython.DatabasePartialSettlement:
		data["database_partial_settlement"] = true
	case portablepython.DatabaseDiscarded:
		data["database_discarded"] = true
	case portablepython.DatabaseInterrupted:
		data["database_uncertain"] = true
	case portablepython.DatabaseRefused, portablepython.DatabaseUnpublished:
		classifyRefusedSettlement(data, reason)
	}
	return &toolrejection.ToolReject{Code: "COMMAND_DATABASE_STOPPED", Data: data, NoFallback: true}
}

// attachDatabaseSettlementFacts preserves confirmed database/file/pending/discarded
// settlement facts when a Python invocation also recorded another terminal stop.
func attachDatabaseSettlementFacts(data map[string]any, ds *portablepython.DatabaseSettlement, fileReport *pythonruntime.SettlementReport) int {
	if ds == nil {
		return 0
	}
	committedDB := committedDatabaseRoots(ds)
	if committedDB > 0 {
		data["database_commits"] = int64(committedDB)
	}
	if publishedFiles := publishedFileEffects(fileReport); publishedFiles > 0 {
		data["database_published_files"] = int64(publishedFiles)
	}
	if ds.OverlayPending {
		data["database_overlay_pending"] = true
	}
	if ds.RestoreAvailable {
		data["database_restore_available"] = true
	}
	if ds.Outcome == portablepython.DatabasePartialSettlement {
		data["database_partial_settlement"] = true
	}
	if ds.Outcome == portablepython.DatabaseDiscarded || ds.DiscardedStatements > 0 {
		data["database_discarded"] = true
	}
	if ds.Outcome == portablepython.DatabaseInterrupted {
		data["database_uncertain"] = true
	}
	return committedDB
}

func settlementFailureDetail(ds *portablepython.DatabaseSettlement) (code, reason string, objects []string) {
	code = ds.Code
	reason = ds.Reason
	if len(ds.Objects) > 0 {
		objects = slices.Clone(ds.Objects)
	}
	for _, ro := range ds.RootOutcomes {
		if ro.Outcome == portablepython.DatabasePublished {
			continue
		}
		if code == "" && ro.Code != "" {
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

// committedDatabaseRoots counts only roots whose typed outcome is DatabasePublished.
// File steps in CommittedSteps never imply a committed database root.
func committedDatabaseRoots(ds *portablepython.DatabaseSettlement) int {
	if ds == nil {
		return 0
	}
	n := 0
	for _, ro := range ds.RootOutcomes {
		if ro.Outcome == portablepython.DatabasePublished {
			n++
		}
	}
	return n
}

func publishedFileEffects(report *pythonruntime.SettlementReport) int {
	if report == nil {
		return 0
	}
	return len(report.Published)
}

func settlementKind(ds *portablepython.DatabaseSettlement, reason string) string {
	if reason != "" {
		return reason
	}
	return string(ds.Outcome)
}

func classifyRefusedSettlement(data map[string]any, reason string) {
	switch reason {
	case "stale_generation", "schema_changed", "root_replaced", "changeset_conflict":
		data["database_conflict"] = true
	case "protected_copy_refused":
		data["database_protected_copy_refused"] = true
	case "invalid_plan":
		data["database_plan_invalid"] = true
	case string(shell.ReviewDenied), "review_pending":
		data["database_review"] = true
	case string(shell.ReadOnly):
		data["database_readonly"] = true
	case string(shell.BudgetExceeded):
		data["database_limit"] = true
	case string(shell.Stale), string(shell.Missing):
		data["database_stale"] = true
	case string(shell.Recovery):
		data["database_recovery"] = true
	case string(shell.AlreadyPublished):
		data["database_replay"] = true
	case string(shell.Uncertain):
		data["database_uncertain"] = true
	case string(shell.Syntax), string(shell.UnknownObject), string(shell.Unsupported):
		data["database_invalid"] = true
	}
}
