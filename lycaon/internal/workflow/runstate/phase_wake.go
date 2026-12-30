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
// EntryID is the run revision at which this phase entry or resume committed and
// remains stable across unrelated variable writes until the next transition or
// resume. ObligationEntryID identifies the phase-entry obligation scope; on a
// same-phase resume it preserves the original entry's obligation scope so
// already-admitted on-enter work is reused rather than restarted.
// WakeOwed records whether this committed entry still owes coordinator delivery.
type PhaseWakeRecord struct {
	EntryID           int64         `json:"entry_id"`
	ObligationEntryID int64         `json:"obligation_entry_id,omitempty"`
	Kind              PhaseWakeKind `json:"kind"`
	Phase             string        `json:"phase"`
	PreviousPhase     string        `json:"previous_phase,omitempty"`
	WakeOwed          bool          `json:"wake_owed,omitempty"`
}

// EffectiveObligationEntryID returns the entry ID that scopes on-enter
// obligations for this phase entry (preserving the original entry across
// same-phase resumes).
func (r PhaseWakeRecord) EffectiveObligationEntryID() int64 {
	if r.ObligationEntryID > 0 {
		return r.ObligationEntryID
	}
	return r.EntryID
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
	if rec.ObligationEntryID > 0 {
		entry["obligation_entry_id"] = rec.ObligationEntryID
	}
	if prev := strings.TrimSpace(rec.PreviousPhase); prev != "" {
		entry["previous_phase"] = prev
	}
	if rec.WakeOwed {
		entry["wake_owed"] = true
	}
	out[phaseWakeVarKey] = entry
	return out
}

// ClearPhaseWakeOwed marks the committed wake for (entryID, phase) as consumed.
// Returns (vars, false) when the run has moved on or the wake is already cleared.
func ClearPhaseWakeOwed(vars map[string]any, run *api.WorkflowRun, entryID int64, phase string) (map[string]any, bool) {
	if run == nil || entryID <= 0 {
		return vars, false
	}
	rec, ok := CommittedPhaseWakeFromVars(vars, run)
	if !ok || !rec.WakeOwed {
		return vars, false
	}
	if rec.EntryID != entryID || strings.TrimSpace(rec.Phase) != strings.TrimSpace(phase) {
		return vars, false
	}
	rec.WakeOwed = false
	return StampPhaseWake(vars, rec), true
}

// HasPhaseWakeVar reports whether vars carries any committed phase_wake record
// (distinguishing rows written after phase_wake existed from genuine legacy rows).
func HasPhaseWakeVar(vars map[string]any) bool {
	raw, ok := vars[phaseWakeVarKey]
	return ok && raw != nil
}

// CommittedPhaseWakeFromVars returns the explicitly committed wake record for
// run's current phase when present in vars, without falling back to run.Revision.
func CommittedPhaseWakeFromVars(vars map[string]any, run *api.WorkflowRun) (PhaseWakeRecord, bool) {
	if run == nil {
		return PhaseWakeRecord{}, false
	}
	phase := strings.TrimSpace(run.CurrentPhase)
	raw, ok := vars[phaseWakeVarKey]
	if !ok || raw == nil {
		return PhaseWakeRecord{}, false
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return PhaseWakeRecord{}, false
	}
	var rec PhaseWakeRecord
	if json.Unmarshal(encoded, &rec) == nil &&
		rec.EntryID > 0 &&
		strings.TrimSpace(rec.Phase) == phase &&
		rec.Kind != "" {
		return rec, true
	}
	return PhaseWakeRecord{}, false
}

// PhaseWakeFromVars returns the committed wake fact for run's current phase
// entry. Unrelated writes that bump run.Revision without transitioning phases
// preserve the committed EntryID and Kind. Published rows that predate
// phase_wake fall back to run.Revision for recovery.
func PhaseWakeFromVars(vars map[string]any, run *api.WorkflowRun) PhaseWakeRecord {
	if run == nil {
		return PhaseWakeRecord{}
	}
	if rec, ok := CommittedPhaseWakeFromVars(vars, run); ok {
		return rec
	}
	phase := strings.TrimSpace(run.CurrentPhase)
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
