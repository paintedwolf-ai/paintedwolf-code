package definition

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/vocabulary"
	"github.com/lycaon/lycaon/pkg/api"
)

// PhaseRole is a phase's declared part in a run. A phase without one claims
// no part, and presentation shows it as unknown.
type PhaseRole string

const (
	// PhaseRoleDraft prepares the blueprint before it is approved.
	PhaseRoleDraft PhaseRole = "draft"
	// PhaseRoleBuild builds the approved blueprint.
	PhaseRoleBuild PhaseRole = "build"
)

// PhaseRoles returns every declared phase role.
func PhaseRoles() []PhaseRole {
	return []PhaseRole{PhaseRoleDraft, PhaseRoleBuild}
}

func parsePhaseRole(phaseID, raw string) (PhaseRole, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	allowed := make([]string, 0, len(PhaseRoles()))
	for _, role := range PhaseRoles() {
		if PhaseRole(raw) == role {
			return role, nil
		}
		allowed = append(allowed, string(role))
	}
	return "", phaseFieldEnumError(phaseID, "role", raw, allowed...)
}

// LoopExit selects the target phase on advance.
type LoopExit string

const (
	LoopExitNext LoopExit = "next"
	LoopExitSelf LoopExit = "self"
)

// EffectiveAdvancePolicy resolves per-phase advance trigger.
func EffectiveAdvancePolicy(m Manifest, phase PhaseDef) api.AdvanceWhenGateMet {
	if phase.AdvanceWhenGateMet != "" {
		return phase.AdvanceWhenGateMet
	}
	if m.Controls.PhaseAdvance.HostOnly() {
		return api.AdvanceWhenGateMetAuto
	}
	return api.AdvanceWhenGateMetCoordinator
}

// EffectiveLoopExit returns loop.exit for a phase (default next).
func EffectiveLoopExit(phase PhaseDef) LoopExit {
	if phase.LoopExit != "" {
		return phase.LoopExit
	}
	return LoopExitNext
}

// PhaseHostPhaseAdvance reports whether the host auto-advances the given phase
// (workflow_advance stays off the coordinator surface when true).
func PhaseHostPhaseAdvance(m Manifest, phaseID string) bool {
	def, ok := m.PhaseByID(phaseID)
	if !ok {
		return m.Controls.PhaseAdvance.HostOnly()
	}
	return EffectiveAdvancePolicy(m, def) == api.AdvanceWhenGateMetAuto
}

// ResolveAdvanceTarget picks the next phase id after a successful advance.
func (m Manifest) ResolveAdvanceTarget(current string) (string, bool) {
	def, ok := m.PhaseByID(current)
	if !ok {
		return m.NextPhase(current)
	}
	if EffectiveLoopExit(def) == LoopExitSelf {
		return def.ID, true
	}
	return m.NextPhase(current)
}

// ResolveAdvanceTargetForRun applies the manifest's explicit child-only edge
// when this run is an invoked subroutine. Root runs retain their ordinary loop.
func (m Manifest) ResolveAdvanceTargetForRun(run *api.WorkflowRun, current string) (string, bool) {
	def, ok := m.PhaseByID(current)
	if ok && RunHasParent(run) {
		if target := strings.TrimSpace(def.ChildNext); target != "" {
			return target, true
		}
	}
	return m.ResolveAdvanceTarget(current)
}

func parseAdvanceWhenGateMet(phaseID, raw string) (api.AdvanceWhenGateMet, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	allowed := make([]string, 0, len(api.AllAdvanceWhenGateMetValues()))
	for _, mode := range api.AllAdvanceWhenGateMetValues() {
		if api.AdvanceWhenGateMet(raw) == mode {
			return mode, nil
		}
		allowed = append(allowed, string(mode))
	}
	return "", phaseFieldEnumError(phaseID, "advance.when_gate_met", raw, allowed...)
}

func parseLoopExit(phaseID, raw string) (LoopExit, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	switch LoopExit(raw) {
	case LoopExitNext, LoopExitSelf:
		return LoopExit(raw), nil
	default:
		return "", phaseFieldEnumError(phaseID, "loop.exit", raw, "next", "self")
	}
}

func phaseFieldEnumError(phaseID, field, got string, allowed ...string) error {
	return fmt.Errorf("phase %q: invalid %s %q (want %s)", phaseID, field, got, strings.Join(allowed, " | "))
}

func PhaseHasGate(def PhaseDef, gate string) bool {
	gate = strings.TrimSpace(gate)
	for _, g := range def.Gates {
		if strings.TrimSpace(g) == gate {
			return true
		}
	}
	return false
}

// PhaseDeliversReport reports whether a phase gates on a leaf declared to
// deliver the run's report.
func PhaseDeliversReport(def PhaseDef) bool {
	for _, g := range def.Gates {
		if vocabulary.PropertiesOf(g).DeliversReport {
			return true
		}
	}
	return false
}

func RunHasParent(run *api.WorkflowRun) bool {
	return run != nil && run.ParentRunID != nil && strings.TrimSpace(*run.ParentRunID) != ""
}
