package runstate

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/conditions"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowintake "github.com/lycaon/lycaon/internal/workflow/intake"
)

// ApplyAutoApproveEffects skips each human approval phase and answers every
// intake question with its declared auto_approve option.
func ApplyAutoApproveEffects(vars map[string]any, manifest workflowdef.Manifest) (map[string]any, error) {
	if !ParameterIsTrue(vars, "auto_approve") {
		return vars, nil
	}
	for _, def := range manifest.PhaseDefs {
		if def.HumanApproval != nil {
			vars = SetHostVar(vars, "phase_skipped."+def.ID, true)
		}
	}
	if bucket, ok := vars["user_feedback"].(map[string]any); ok {
		for _, def := range manifest.PhaseDefs {
			if len(def.Intake) > 0 {
				delete(bucket, def.ID)
			}
		}
	}
	catalog, err := workflowintake.Bundled()
	if err != nil {
		return vars, err
	}
	for _, def := range manifest.PhaseDefs {
		for _, key := range def.Intake {
			q, ok := catalog.Get(key)
			if !ok {
				return vars, fmt.Errorf("unknown intake key %q", key)
			}
			vars = SetDecisionChoice(vars, key, q.AutoApprove, "")
			vars = SetHostVar(vars, "intake."+key, q.AutoApprove)
		}
	}
	// Stamp consulted gates for auto-approved phases.
	for _, def := range manifest.PhaseDefs {
		for _, g := range def.Gates {
			if strings.HasPrefix(g, "hitl_consulted:") {
				vars = StampHitlConsulted(vars, def.ID)
				break
			}
		}
	}
	return vars, nil
}

func ApplyMergedParams(vars map[string]any, params map[string]string) map[string]any {
	vars = CloneVars(vars)
	for name, val := range params {
		if val != "" {
			vars = SetHostVar(vars, "params."+name, val)
		}
	}
	return vars
}

func RecordWorkflowArtifactParams(vars map[string]any, manifest workflowdef.Manifest) map[string]any {
	if manifest.Blueprint == nil {
		return vars
	}
	for name, spec := range manifest.Parameters {
		if spec.Type != "depth" {
			continue
		}
		if val, ok := DotPathString(vars, "params."+name); ok {
			vars = SetHostVar(vars, "artifact."+manifest.Blueprint.ID+"."+name, val)
		}
	}
	return vars
}

func StampDepthParamSkips(vars map[string]any, manifest workflowdef.Manifest) map[string]any {
	for _, def := range manifest.PhaseDefs {
		if def.DepthParam == "" {
			continue
		}
		vars = ResolveDepthSkip(vars, def.ID, def.DepthParam)
		if def.ReviewLoop != nil && conditions.DotPathTruthy(vars, "phase_skipped."+def.ID) {
			key := strings.TrimSpace(def.ReviewLoop.EvidenceKey)
			if key != "" {
				vars = SetGateSatisfied(vars, "evidence_passed:"+key, true)
			}
		}
	}
	return vars
}

func DotPathString(vars map[string]any, path string) (string, bool) {
	v, ok := conditions.DotPathGet(vars, path)
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return strings.TrimSpace(s), ok && s != ""
}

func ResolveDepthSkip(vars map[string]any, phaseID, paramName string) map[string]any {
	level, err := DepthParamLevel(vars, paramName)
	if err != nil || level != workflowdef.DepthNone {
		return vars
	}
	vars = SetHostVar(vars, "phase_skipped."+phaseID, true)
	return vars
}

func DepthParamLevel(vars map[string]any, paramName string) (workflowdef.DepthLevel, error) {
	paramName = strings.TrimSpace(paramName)
	if paramName == "" {
		return workflowdef.DepthLight, nil
	}
	path := "params." + paramName
	raw, ok := DotPathString(vars, path)
	if !ok {
		return workflowdef.DepthLight, nil
	}
	return workflowdef.ParseDepthLevel(raw)
}

func ParameterIsTrue(vars map[string]any, name string) bool {
	raw, ok := DotPathString(vars, "params."+name)
	return ok && strings.EqualFold(strings.TrimSpace(raw), "true")
}
