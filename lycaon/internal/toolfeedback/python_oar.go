package toolfeedback

import (
	"strings"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// publishPythonOARFacts feeds structured PY05 recovery facts into GuardContext
// BEFORE OAR rule evaluation and pack rendering so the pack itself consumes
// the facts and renders the single authoritative model-visible advice.
// Nothing is serialized as a second routing object in refusal details.
func publishPythonOARFacts(gc *oar.GuardContext, tr *toolrejection.ToolReject) {
	if gc == nil || tr == nil || !needsPythonOARRecovery(gc, tr) {
		return
	}
	admittedRunner := stringFromMap(tr.Data, "admitted_project_runner")
	surface := pythonevidence.ReachableSurfaceFromRequest(gc.Reach, isReadOnlyPosture(gc, tr), admittedRunner)
	facts := pythonevidence.BuildOARRecoveryFacts(surface, recoveryStopContextFromGuard(gc, tr))

	if gc.ObservationData == nil {
		gc.ObservationData = map[string]any{}
	}
	if facts.StoppedOperation != "" && stringFromMap(gc.ObservationData, "command") == "" {
		gc.ObservationData["command"] = facts.StoppedOperation
	}
	if facts.Conflict != nil {
		if stringFromMap(gc.ObservationData, "path") == "" && facts.Conflict.Target.RelPath != "" {
			gc.ObservationData["path"] = facts.Conflict.Target.RelPath
		}
		if stringFromMap(gc.ObservationData, "expected_revision") == "" && facts.Conflict.ExpectedRevision != "" {
			gc.ObservationData["expected_revision"] = facts.Conflict.ExpectedRevision
		}
		if stringFromMap(gc.ObservationData, "observed_revision") == "" && facts.Conflict.ActualRevision != "" {
			gc.ObservationData["observed_revision"] = facts.Conflict.ActualRevision
		}
		if _, exists := gc.ObservationData["revision_change_observed"]; !exists {
			gc.ObservationData["revision_change_observed"] = true
		}
	}
	if facts.PendingHeldOperationID != "" {
		gc.ObservationData["pending_held_operation_id"] = facts.PendingHeldOperationID
	}
	if facts.BundledUnavailable {
		gc.ObservationData["python_bundled_unavailable"] = true
		hostPathAvail, _ := tr.Data["python_path_alternative_available"].(bool)
		hostExtAvail, _ := tr.Data["python_external_alternative_available"].(bool)
		pathAllowed := facts.PathAlternativeAllowed && hostPathAvail
		extAllowed := facts.ExternalAlternativeAllowed && pathAllowed && hostExtAvail
		gc.ObservationData["python_path_alternative_available"] = pathAllowed
		gc.ObservationData["python_external_alternative_available"] = extAllowed
		gc.ObservationData["python_prior_effects_completed"] = facts.HasPriorEffects
		gc.ObservationData["python_prior_effects_uncertain"] = facts.HasPriorUncertain
	}
	if facts.ReadOnlyFormOnly && stringFromMap(gc.ObservationData, "expected_form") == "" {
		gc.ObservationData["expected_form"] = "read_only"
	}
}

func needsPythonOARRecovery(gc *oar.GuardContext, tr *toolrejection.ToolReject) bool {
	if gc == nil || tr == nil {
		return false
	}
	if gc.Invocation.Tool == "python" {
		return true
	}
	if tr.Data != nil {
		if guest, ok := tr.Data["python_guest"].(bool); ok && guest {
			return true
		}
		if unavail, ok := tr.Data["python_bundled_unavailable"].(bool); ok && unavail {
			return true
		}
		if stringFromMap(tr.Data, "runtime_kind") == pythonevidence.RuntimeKindPortablePython {
			return true
		}
	}
	return false
}

// isReadOnlyPosture determines read-only posture strictly from resolved
// session posture, worker mutation capability, and structured effect facts —
// never from profile-name substring heuristics.
func isReadOnlyPosture(gc *oar.GuardContext, tr *toolrejection.ToolReject) bool {
	if gc != nil {
		posture := strings.ToLower(strings.TrimSpace(gc.Session.SessionPosture))
		if posture == "ask" || posture == "read_only" {
			return true
		}
		if gc.Session.WorkerLeg && !gc.Workers.ProfileMutationCapable {
			return true
		}
	}
	if tr != nil && tr.Data != nil {
		if ro, ok := tr.Data["read_only"].(bool); ok && ro {
			return true
		}
		if form := strings.ToLower(stringFromMap(tr.Data, "expected_form")); form == "read_only" {
			return true
		}
	}
	return false
}

func recoveryStopContextFromGuard(gc *oar.GuardContext, tr *toolrejection.ToolReject) pythonevidence.RecoveryStopContext {
	data := tr.Data
	stoppedOp := stringFromMap(data, "stopped_operation")
	if stoppedOp == "" {
		stoppedOp = stringFromMap(data, "command")
	}
	target := stringFromMap(data, "path")
	if target == "" {
		target = stringFromMap(data, "target")
	}
	var conflict *pythonruntime.RevisionConflict
	if exp, obs := stringFromMap(data, "expected_revision"), stringFromMap(data, "observed_revision"); exp != "" || obs != "" {
		conflict = &pythonruntime.RevisionConflict{
			Target:           pythonruntime.CanonicalTarget{RelPath: target},
			ExpectedRevision: exp,
			ActualRevision:   obs,
		}
	}
	bundledUnavail, _ := data["python_bundled_unavailable"].(bool)
	priorCompleted := intFromMap(data, "prior_completed_effects")
	if progCompleted := intFromMap(data, "program_completed_effects"); progCompleted > priorCompleted {
		priorCompleted = progCompleted
	}
	priorUncertain := intFromMap(data, "prior_uncertain_effects")
	if progUncertain := intFromMap(data, "program_uncertain_effects"); progUncertain > priorUncertain {
		priorUncertain = progUncertain
	}
	return pythonevidence.RecoveryStopContext{
		PolicyCode:            pythonruntime.StopCode(strings.TrimSpace(tr.Code)),
		InitiatingTool:        gc.Invocation.Tool,
		StageName:             stringFromMap(data, "stage_name"),
		ChildOperation:        stringFromMap(data, "child_operation"),
		RuntimeKind:           stringFromMap(data, "runtime_kind"),
		BundledUnavailable:    bundledUnavail,
		StoppedOperationID:    stringFromMap(data, "stopped_operation_id"),
		StoppedOperation:      stoppedOp,
		PriorCompletedEffects: priorCompleted,
		PriorUncertainEffects: priorUncertain,
		ExitCode:              intFromMap(data, "exit_code"),
		HeldOperationID:       stringFromMap(data, "held_operation_id"),
		Target:                target,
		Conflict:              conflict,
	}
}

func stringFromMap(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}

func intFromMap(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}
