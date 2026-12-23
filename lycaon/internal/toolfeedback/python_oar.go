package toolfeedback

import (
	"cmp"
	"strings"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// publishPythonOARFacts adds the stopped operation, revision conflict and held
// operation of a refused python call to the facts its policy copy renders.
func publishPythonOARFacts(gc *oar.GuardContext, tr *toolrejection.ToolReject) {
	if !needsPythonOARRecovery(gc, tr) {
		return
	}
	if gc.ObservationData == nil {
		gc.ObservationData = map[string]any{}
	}
	setMissing := func(key, value string) {
		if value != "" && stringFromMap(gc.ObservationData, key) == "" {
			gc.ObservationData[key] = value
		}
	}
	data := tr.Data
	setMissing("command", cmp.Or(stringFromMap(data, "stopped_operation"), stringFromMap(data, "command")))
	expected, observed := stringFromMap(data, "expected_revision"), stringFromMap(data, "observed_revision")
	if expected != "" || observed != "" {
		setMissing("path", cmp.Or(stringFromMap(data, "path"), stringFromMap(data, "target")))
		setMissing("expected_revision", expected)
		setMissing("observed_revision", observed)
		if _, exists := gc.ObservationData["revision_change_observed"]; !exists {
			gc.ObservationData["revision_change_observed"] = true
		}
	}
	if held := stringFromMap(data, "held_operation_id"); held != "" {
		gc.ObservationData["pending_held_operation_id"] = held
	}
	if tr.Code == policycode.CommandEffectNotAllowed && isReadOnlyPosture(gc, tr) {
		setMissing("expected_form", "read_only")
	}
}

func needsPythonOARRecovery(gc *oar.GuardContext, tr *toolrejection.ToolReject) bool {
	return gc != nil && tr != nil && gc.Invocation.Tool == "python"
}

// isReadOnlyPosture determines read-only posture strictly from the session's
// ask mode, worker mutation capability, and structured effect facts.
func isReadOnlyPosture(gc *oar.GuardContext, tr *toolrejection.ToolReject) bool {
	if gc != nil {
		if sessionAsksOnly(gc) {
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

func stringFromMap(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}
