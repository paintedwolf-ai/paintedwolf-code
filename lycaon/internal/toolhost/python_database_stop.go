package toolhost

import (
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// PythonDatabaseSettlementStop converts a non-published staged database
// settlement outcome into a typed OAR rejection. Only host settlement facts
// are projected; committed database effects are preserved and never suggested
// for replay.
func PythonDatabaseSettlementStop(ds *portablepython.DatabaseSettlement) *toolrejection.ToolReject {
	if ds == nil {
		return nil
	}
	switch ds.Outcome {
	case "", portablepython.DatabasePublished, portablepython.DatabaseOverlayPending, portablepython.DatabaseCommitting:
		return nil
	}
	code, reason, objects := settlementFailureDetail(ds)
	if code == shell.CodeShapeUnsupported {
		data := map[string]any{
			"tool":                  "python",
			"database_shape_reason": reason,
		}
		if len(objects) > 0 {
			data["database_objects"] = objects
		}
		return &toolrejection.ToolReject{Code: shell.CodeShapeUnsupported, Data: data, NoFallback: true}
	}
	committed := committedDatabaseRoots(ds)
	data := map[string]any{
		"tool":                      "python",
		"database_kind":             settlementKind(ds, reason),
		"database_commits":          int64(committed),
		"program_effects_final":     ds.Outcome != portablepython.DatabaseInterrupted,
		"program_completed_effects": int64(committed),
		"program_uncertain_effects": int64(0),
	}
	if len(objects) > 0 {
		data["database_objects"] = objects
	}
	if len(ds.CommittedSteps) > 0 {
		data["database_committed_steps"] = slices.Clone(ds.CommittedSteps)
	}
	if ds.RestoreAvailable {
		data["database_restore_available"] = true
	}
	switch ds.Outcome {
	case portablepython.DatabasePartialSettlement:
		data["database_partial_settlement"] = true
	case portablepython.DatabaseDiscarded:
		data["database_discarded"] = true
	case portablepython.DatabaseInterrupted:
		data["database_uncertain"] = true
		data["program_uncertain_effects"] = int64(1)
	case portablepython.DatabaseRefused, portablepython.DatabaseUnpublished:
		classifyRefusedSettlement(data, reason)
	}
	return &toolrejection.ToolReject{Code: "COMMAND_DATABASE_STOPPED", Data: data, NoFallback: true}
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
		if ro.Code == shell.CodeShapeUnsupported {
			return ro.Code, ro.Reason, slices.Clone(ro.Objects)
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

func committedDatabaseRoots(ds *portablepython.DatabaseSettlement) int {
	n := 0
	for _, ro := range ds.RootOutcomes {
		if ro.Outcome == portablepython.DatabasePublished {
			n++
		}
	}
	if n == 0 && ds.Outcome == portablepython.DatabasePartialSettlement && len(ds.CommittedSteps) > 0 {
		return len(ds.CommittedSteps)
	}
	return n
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
	case "invalid_plan", "protected_copy_refused":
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
