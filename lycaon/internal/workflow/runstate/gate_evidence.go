package runstate

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/questionledgers"
)

const gateEvidenceKey = "gate_evidence"

// AcceptGate satisfies gate with evidence of the given kind. ref identifies
// the evidence, empty when the kind has none.
func AcceptGate(vars map[string]any, gate string, kind questionledgers.GateEvidenceKind, ref string) map[string]any {
	vars = PassGate(vars, gate)
	evidence := cloneMapVar(vars, gateEvidenceKey)
	accepted := map[string]any{"kind": string(kind)}
	if ref != "" {
		accepted["ref"] = ref
	}
	evidence[gate] = accepted
	vars[gateEvidenceKey] = evidence
	return vars
}

// PassGate lets a run go on past a gate that nothing had to satisfy: its phase
// was skipped, or another gate stood in for it. Evidence the gate has is kept.
func PassGate(vars map[string]any, gate string) map[string]any {
	if gate == "human_approval" {
		vars = SetHumanApprovalIssued(vars, true)
	}
	return setGate(vars, gate, true)
}

// ResetGate withdraws gate and its evidence, so its phase asks for it again.
func ResetGate(vars map[string]any, gate string) map[string]any {
	vars = setGate(vars, gate, false)
	evidence := cloneMapVar(vars, gateEvidenceKey)
	delete(evidence, gate)
	vars[gateEvidenceKey] = evidence
	return vars
}

func setGate(vars map[string]any, gate string, passed bool) map[string]any {
	vars = CloneVars(vars)
	gates := cloneMapVar(vars, "gates")
	gates[gate] = passed
	vars["gates"] = gates
	return vars
}

func cloneMapVar(vars map[string]any, key string) map[string]any {
	current, _ := vars[key].(map[string]any)
	out := make(map[string]any, len(current)+1)
	maps.Copy(out, current)
	return out
}

// GateEvidence returns the evidence of every gate that has some.
func GateEvidence(vars map[string]any) (map[string]questionledgers.GateEvidence, error) {
	stored, ok := vars[gateEvidenceKey]
	if !ok {
		return nil, nil
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return nil, fmt.Errorf("encode gate evidence: %w", err)
	}
	var evidence map[string]questionledgers.GateEvidence
	if err := json.Unmarshal(raw, &evidence); err != nil {
		return nil, fmt.Errorf("decode gate evidence: %w", err)
	}
	return evidence, nil
}

// SettleGateEvidence compares the gate evidence of a run before and after a
// write. It returns after with each new piece of evidence bound to the visit
// it belongs to, and the changes in gate order. A gate computed as met belongs
// to the visit the run leaves, and every other gate to the one it is in then.
func SettleGateEvidence(before, after map[string]any, left, now questionledgers.PhaseVisit) (map[string]any, []questionledgers.GateChange, error) {
	had, err := GateEvidence(before)
	if err != nil {
		return nil, nil, err
	}
	has, err := GateEvidence(after)
	if err != nil {
		return nil, nil, err
	}
	var changes []questionledgers.GateChange
	settled := make(map[string]any, len(has))
	names := slices.Collect(maps.Keys(had))
	for gate := range has {
		if _, known := had[gate]; !known {
			names = append(names, gate)
		}
	}
	slices.Sort(names)
	for _, gate := range names {
		old, was := had[gate]
		current, is := has[gate]
		if is && current.PhaseVisit == (questionledgers.PhaseVisit{}) {
			current.PhaseVisit = now
			if current.Kind == questionledgers.GatePredicate {
				current.PhaseVisit = left
			}
		}
		if is {
			settled[gate] = current
		}
		if was && is && old == current {
			continue
		}
		if was {
			reason := questionledgers.GatePhaseReset
			if is {
				reason = questionledgers.GateEvidenceSuperseded
			}
			changes = append(changes, questionledgers.GateChange{Gate: gate, Evidence: old, Withdrawn: reason})
		}
		if is {
			changes = append(changes, questionledgers.GateChange{Gate: gate, Evidence: current})
		}
	}
	if len(settled) == 0 {
		if _, stored := after[gateEvidenceKey]; !stored {
			return after, changes, nil
		}
	}
	after = CloneVars(after)
	after[gateEvidenceKey] = settled
	return after, changes, nil
}
