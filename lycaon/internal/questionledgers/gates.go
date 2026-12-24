package questionledgers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// GateEvidenceKind names what satisfied a workflow gate.
type GateEvidenceKind string

const (
	GateHumanApproval  GateEvidenceKind = "human_approval"
	GateAutoApproval   GateEvidenceKind = "auto_approval"
	GateReviewVerdict  GateEvidenceKind = "review_verdict"
	GateDeliveryReport GateEvidenceKind = "delivery_report"
	GateFanoutPlan     GateEvidenceKind = "fanout_plan"
	// GatePredicate is a gate the host computed as met when the run left its phase.
	GatePredicate GateEvidenceKind = "predicate"
	// GatePreUpgrade is a gate satisfied before evidence was recorded.
	GatePreUpgrade GateEvidenceKind = "pre_upgrade"
)

// GateWithdrawal names why accepted gate evidence stopped counting.
type GateWithdrawal string

const (
	GatePhaseReset         GateWithdrawal = "phase_reset"
	GateEvidenceSuperseded GateWithdrawal = "evidence_superseded"
)

// PhaseVisit is one stay of a run in a phase. Entry counts the run's phase
// entries, so a phase entered again is another visit.
type PhaseVisit struct {
	Phase string `json:"phase,omitempty"`
	Entry int64  `json:"entry,omitempty"`
}

func (v PhaseVisit) requirementID(kind, runID, name string) string {
	return strings.Join([]string{kind, runID, v.Phase, strconv.FormatInt(v.Entry, 10), name}, ":")
}

// TransitionID identifies the requirement that run may move to target during this visit.
func (v PhaseVisit) TransitionID(runID, target string) string {
	return v.requirementID("transition", runID, target)
}

// GateID identifies the requirement that a declared gate is met during this visit.
func (v PhaseVisit) GateID(runID, gate string) string { return v.requirementID("gate", runID, gate) }

// GateEvidence is what satisfies a gate, with the visit it was accepted in. A
// zero visit has not been stored yet.
type GateEvidence struct {
	Kind GateEvidenceKind `json:"kind"`
	// Ref identifies the approval, verdict, report or plan, empty when the kind has none.
	Ref string `json:"ref,omitempty"`
	PhaseVisit
}

// GateChange is one gate of a run gaining evidence or losing it. Withdrawn is
// empty for accepted evidence.
type GateChange struct {
	Gate      string
	Evidence  GateEvidence
	Withdrawn GateWithdrawal
}

// AppendGateEventsTx records changes, in order, as events of the run at revision.
func AppendGateEventsTx(ctx context.Context, tx *sql.Tx, runID string, revision int64, changes []GateChange) error {
	for i, change := range changes {
		payload, err := json.Marshal(struct {
			Gate string `json:"gate"`
			GateEvidence
		}{change.Gate, change.Evidence})
		if err != nil {
			return fmt.Errorf("encode gate evidence: %w", err)
		}
		event := EventInput{
			Kind: "gate_accepted", TaskID: runID, RequirementID: change.Evidence.GateID(runID, change.Gate),
			SourceRecordID: fmt.Sprintf("%d:%d", revision, i), RequirementState: string(ReqMet),
			Reason: string(change.Evidence.Kind), PayloadJSON: string(payload), CreatedAt: time.Now().UTC(),
		}
		if change.Withdrawn != "" {
			event.Kind, event.RequirementState, event.Reason = "gate_withdrawn", string(ReqOpen), string(change.Withdrawn)
		}
		if _, err := AppendEventTx(ctx, tx, event); err != nil {
			return fmt.Errorf("record gate %s of run %s: %w", change.Gate, runID, err)
		}
	}
	return nil
}
