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
// EntryID is the run revision at which this phase entry committed and remains
// stable across unrelated variable writes until the next transition or resume.
type PhaseWakeRecord struct {
	EntryID       int64         `json:"entry_id"`
	Kind          PhaseWakeKind `json:"kind"`
	Phase         string        `json:"phase"`
	PreviousPhase string        `json:"previous_phase,omitempty"`
}

// StampPhaseWake records rec in vars for the transaction that commits rec.EntryID.
func StampPhaseWake(vars map[string]any, rec PhaseWakeRecord) map[string]any {
	out := CloneVars(vars)
	if out == nil {
		out = map[string]any{}
	}
	entry := map[string]any{
		"entry_id": rec.EntryID,
		"kind":     string(rec.Kind),
		"phase":    strings.TrimSpace(rec.Phase),
	}
	if prev := strings.TrimSpace(rec.PreviousPhase); prev != "" {
		entry["previous_phase"] = prev
	}
	out[phaseWakeVarKey] = entry
	return out
}

// PhaseWakeFromVars returns the committed wake fact for run's current phase
// entry. Unrelated writes that bump run.Revision without transitioning phases
// preserve the committed EntryID and Kind.
func PhaseWakeFromVars(vars map[string]any, run *api.WorkflowRun) PhaseWakeRecord {
	if run == nil {
		return PhaseWakeRecord{}
	}
	phase := strings.TrimSpace(run.CurrentPhase)
	if raw, ok := vars[phaseWakeVarKey]; ok && raw != nil {
		if encoded, err := json.Marshal(raw); err == nil {
			var rec PhaseWakeRecord
			if json.Unmarshal(encoded, &rec) == nil &&
				rec.EntryID > 0 &&
				strings.TrimSpace(rec.Phase) == phase &&
				rec.Kind != "" {
				return rec
			}
		}
	}
	if run.Revision <= 1 {
		entryID := run.Revision
		if entryID <= 0 {
			entryID = 1
		}
		return PhaseWakeRecord{
			EntryID: entryID,
			Kind:    PhaseWakeEntry,
			Phase:   phase,
		}
	}
	return PhaseWakeRecord{
		EntryID:       run.Revision,
		Kind:          PhaseWakeResume,
		Phase:         phase,
		PreviousPhase: phase,
	}
}
