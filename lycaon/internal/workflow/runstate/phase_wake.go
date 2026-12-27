package runstate

import (
	"encoding/json"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

const phaseWakeVarKey = "phase_wake"

// PhaseWakeKind records what kind of coordinator wake the committed transition
// at a run revision owes.
type PhaseWakeKind string

const (
	// PhaseWakeEntry marks entry into a new or initial phase.
	PhaseWakeEntry PhaseWakeKind = "entry"
	// PhaseWakeReenter marks self-reentry into the same phase.
	PhaseWakeReenter PhaseWakeKind = "reenter"
	// PhaseWakeResume marks resuming an already-entered phase.
	PhaseWakeResume PhaseWakeKind = "resume"
)

// PhaseWakeRecord is the committed transition fact that both initial delivery
// and replay/recovery read to decide entry, reentry, or ordinary resume.
type PhaseWakeRecord struct {
	Revision            int64         `json:"revision"`
	Kind                PhaseWakeKind `json:"kind"`
	Phase               string        `json:"phase"`
	PreviousPhase       string        `json:"previous_phase,omitempty"`
	AfterApprovalCancel bool          `json:"after_approval_cancel,omitempty"`
}

// StampPhaseWake records rec in vars for the transaction that commits
// rec.Revision.
func StampPhaseWake(vars map[string]any, rec PhaseWakeRecord) map[string]any {
	out := CloneVars(vars)
	if out == nil {
		out = map[string]any{}
	}
	entry := map[string]any{
		"revision": rec.Revision,
		"kind":     string(rec.Kind),
		"phase":    strings.TrimSpace(rec.Phase),
	}
	if prev := strings.TrimSpace(rec.PreviousPhase); prev != "" {
		entry["previous_phase"] = prev
	}
	if rec.AfterApprovalCancel {
		entry["after_approval_cancel"] = true
	}
	out[phaseWakeVarKey] = entry
	return out
}

// PhaseWakeFromVars returns the committed wake fact for run at its current
// revision. If no record matches run.Revision and run.CurrentPhase (for
// example after Pause -> Resume), initial revision 1 is an entry and later
// revisions are ordinary resumes.
func PhaseWakeFromVars(vars map[string]any, run *api.WorkflowRun) PhaseWakeRecord {
	if run == nil {
		return PhaseWakeRecord{}
	}
	phase := strings.TrimSpace(run.CurrentPhase)
	if raw, ok := vars[phaseWakeVarKey]; ok && raw != nil {
		if encoded, err := json.Marshal(raw); err == nil {
			var rec PhaseWakeRecord
			if json.Unmarshal(encoded, &rec) == nil &&
				rec.Revision == run.Revision &&
				strings.TrimSpace(rec.Phase) == phase &&
				rec.Kind != "" {
				return rec
			}
		}
	}
	if run.Revision <= 1 {
		return PhaseWakeRecord{
			Revision: run.Revision,
			Kind:     PhaseWakeEntry,
			Phase:    phase,
		}
	}
	return PhaseWakeRecord{
		Revision:      run.Revision,
		Kind:          PhaseWakeResume,
		Phase:         phase,
		PreviousPhase: phase,
	}
}

// CarryPhaseWakeRevision preserves a committed phase-entry wake record when
// phase-entry bookkeeping updates vars in the same phase before delivery.
func CarryPhaseWakeRevision(vars map[string]any, run *api.WorkflowRun) map[string]any {
	if run == nil {
		return vars
	}
	rec := PhaseWakeFromVars(vars, run)
	if rec.Revision != run.Revision || rec.Kind == "" || strings.TrimSpace(rec.Phase) != strings.TrimSpace(run.CurrentPhase) {
		return vars
	}
	rec.Revision = run.Revision + 1
	return StampPhaseWake(vars, rec)
}
