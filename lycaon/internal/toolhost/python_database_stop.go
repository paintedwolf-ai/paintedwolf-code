package toolhost

import (
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// PythonDatabaseSettlementStop converts a non-published staged database
// settlement outcome into a typed OAR rejection. Confirmed database commits,
// published files, pending file changes, discarded staging, and uncertain
// effects are derived strictly from their respective typed facts.
func PythonDatabaseSettlementStop(ds *portablepython.DatabaseSettlement, fileReport *pythonruntime.SettlementReport) *toolrejection.ToolReject {
	if ds == nil {
		return nil
	}
	switch ds.Outcome {
	case "", portablepython.DatabaseCommitting:
		return nil
	case portablepython.DatabasePublished, portablepython.DatabaseOverlayPending:
		// A saved change with a reason left work that follows a commit undone.
		if ds.Reason == "" {
			return nil
		}
	case portablepython.DatabaseRefused, portablepython.DatabasePartialSettlement,
		portablepython.DatabaseInterrupted, portablepython.DatabaseDiscarded:
	}
	code, reason, objects := settlementFailureDetail(ds)
	committedDB := committedDatabaseChanges(ds)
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
	if code == policycode.CommandDatabaseShapeUnsupported {
		noteDatabaseShape(data, shell.UnsupportedShapeReason(reason))
		if !hasConfirmedOrUncertain {
			return &toolrejection.ToolReject{Code: policycode.CommandDatabaseShapeUnsupported, Data: data, NoFallback: true}
		}
	}
	data["database_kind"] = settlementKind(ds, reason)
	stop := policycode.CommandDatabaseStopped
	switch ds.Outcome {
	case portablepython.DatabasePartialSettlement:
		data["database_partial_settlement"] = true
	case portablepython.DatabaseDiscarded:
		data["database_discarded"] = true
	case portablepython.DatabaseInterrupted:
		data["database_uncertain"] = true
		stop = policycode.CommandDatabaseStateUnverified
	case portablepython.DatabaseCommitting, portablepython.DatabasePublished, portablepython.DatabaseOverlayPending:
		stop = classifyDatabaseKind(data, shell.ErrorKind(reason), nil)
	case portablepython.DatabaseRefused:
		stop = classifyRefusedSettlement(data, reason, settlementReviewPending(ds))
	}
	return &toolrejection.ToolReject{Code: stop, Data: data, NoFallback: true}
}

// attachDatabaseSettlementFacts preserves confirmed database/file/pending/discarded
// settlement facts when a Python invocation also recorded another terminal stop.
func attachDatabaseSettlementFacts(data map[string]any, ds *portablepython.DatabaseSettlement, fileReport *pythonruntime.SettlementReport) int {
	if ds == nil {
		return 0
	}
	committedDB := committedDatabaseChanges(ds)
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

func settlementFailureDetail(ds *portablepython.DatabaseSettlement) (code policycode.Code, reason string, objects []string) {
	code = ds.Code
	reason = ds.Reason
	if len(ds.Objects) > 0 {
		objects = slices.Clone(ds.Objects)
	}
	for _, ro := range ds.RootOutcomes {
		if ro.Outcome == portablepython.DatabasePublished {
			continue
		}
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

// committedDatabaseChanges counts the roots whose typed outcome is
// DatabasePublished and the record commits. File steps in CommittedSteps never
// imply either.
func committedDatabaseChanges(ds *portablepython.DatabaseSettlement) int {
	if ds == nil {
		return 0
	}
	n := ds.RecordCommits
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

// settlementReviewPending reports whether a person can still authorize the
// refused change. Any other approval refusal is final for this invocation.
func settlementReviewPending(ds *portablepython.DatabaseSettlement) bool {
	return slices.ContainsFunc(ds.RootOutcomes, func(ro portablepython.DatabaseRootOutcome) bool {
		return ro.Review != nil && ro.Review.Decision == shell.ReviewDecisionPending
	})
}

// classifyRefusedSettlement records the refusal's typed cause and returns the
// code for it. The codes agree with DatabaseStop for the same shell kind.
func classifyRefusedSettlement(data map[string]any, reason string, reviewPending bool) policycode.Code {
	switch reason {
	case "stale_generation", "schema_changed", "root_replaced", "changeset_conflict":
		data["database_conflict"] = true
		return policycode.CommandDatabaseStopped
	case string(shell.ReviewDenied), portablepython.FileChangeRefusedReason:
		data["database_denied"] = true
		if reviewPending {
			data["database_review"] = true
		}
		return policycode.CommandDatabaseStopped
	}
	return classifyDatabaseKind(data, shell.ErrorKind(reason), nil)
}
