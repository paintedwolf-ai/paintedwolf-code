package guard

import (
	"strings"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/spawn"
)

// ObserveCoordinatorSynthesisWrapupTool publishes wrapup-surface tool facts.
func ObserveCoordinatorSynthesisWrapupTool(surfaceID, toolName string, toolOffered bool, gc *oar.GuardContext) {
	if gc == nil {
		return
	}
	gc.Session.Surface = strings.TrimSpace(surfaceID)
	toolName = strings.TrimSpace(strings.ToLower(toolName))
	gc.Invocation.Tool = toolName
	gc.DeriveToolClassFacts()
	if gc.Session.Surface != spawn.SurfaceImplementSynthesis || toolName == "" {
		return
	}
	forbidden := !toolOffered
	gc.Workflow.SynthesisWrapupToolForbidden = forbidden
	if forbidden {
		gc.PutRejectData(policycode.CoordinatorSynthesisWrapupOnly.String(), map[string]any{"tool": toolName})
	}
}
