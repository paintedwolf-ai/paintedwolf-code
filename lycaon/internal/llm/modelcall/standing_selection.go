package modelcall

import (
	"fmt"
	"slices"
	"strings"
)

// StandingActivation records one explicit successful request_tools activation
// whose tools currently stand in the session, keyed by a distinct monotonic
// sequence ID (one per activating request).
type StandingActivation struct {
	ID    uint64
	Tools []string
}

// StandingState carries the typed standing-prefix decision facts for one
// request before provider dispatch. Adjacent dispatched StandingState values
// are compared at dispatch time so discarded or retried plans neither consume
// an activation nor advance the baseline surface.
type StandingState struct {
	SurfaceID   string
	Activations []StandingActivation
	// Offered lists the tools the request's reader is offered.
	Offered []string
	// ProcedureTools lists the sorted offered tools of Activations that
	// participate in standing:host-tool-procedures for this request.
	ProcedureTools []string
}

// Clone returns an independent copy of s suitable for request detachment and
// dispatch baseline retention.
func (s StandingState) Clone() StandingState {
	out := StandingState{
		SurfaceID:      s.SurfaceID,
		Offered:        slices.Clone(s.Offered),
		ProcedureTools: slices.Clone(s.ProcedureTools),
	}
	if len(s.Activations) == 0 {
		return out
	}
	out.Activations = make([]StandingActivation, len(s.Activations))
	for i, act := range s.Activations {
		out.Activations[i] = StandingActivation{
			ID:    act.ID,
			Tools: slices.Clone(act.Tools),
		}
	}
	return out
}

// StandingRequestID formats the scoped request identifier for one activation.
func StandingRequestID(activationID uint64) string {
	return fmt.Sprintf("request_tools:%d", activationID)
}

// EligibleActivationsSince returns the distinct activations present in s whose
// IDs were not present in previous and which brought a tool into the request
// that participates in its procedures. A tool previous already offered was
// there without the activation, which then explains no change.
func (s StandingState) EligibleActivationsSince(previous StandingState) []StandingActivation {
	if len(s.Activations) == 0 || len(s.ProcedureTools) == 0 {
		return nil
	}
	offeredBefore := make(map[string]bool, len(previous.Offered))
	for _, name := range previous.Offered {
		offeredBefore[strings.TrimSpace(name)] = true
	}
	addedProc := make(map[string]bool, len(s.ProcedureTools))
	for _, name := range s.ProcedureTools {
		if name = strings.TrimSpace(name); name != "" && !offeredBefore[name] {
			addedProc[name] = true
		}
	}
	if len(addedProc) == 0 {
		return nil
	}
	seen := make(map[uint64]bool, len(previous.Activations)+len(s.Activations))
	for _, act := range previous.Activations {
		if act.ID > 0 {
			seen[act.ID] = true
		}
	}
	var out []StandingActivation
	for _, act := range s.Activations {
		if act.ID == 0 || seen[act.ID] {
			continue
		}
		seen[act.ID] = true
		participating := false
		for _, tool := range act.Tools {
			if addedProc[strings.TrimSpace(tool)] {
				participating = true
				break
			}
		}
		if !participating {
			continue
		}
		out = append(out, StandingActivation{
			ID:    act.ID,
			Tools: slices.Clone(act.Tools),
		})
	}
	return out
}

// TransitionReceipts binds standing-prefix decision facts to two actual
// dispatches. A discarded or failed plan never advances the baseline, and
// coincident workflow surface transitions and eligible request_tools
// activations are both preserved.
func (s StandingState) TransitionReceipts(previous StandingState, before map[string]PromptSourceEntry, after []PromptSourceEntry) []PromptChangeReceipt {
	current := make(map[string]PromptSourceEntry)
	var revision string
	for _, entry := range after {
		if entry.Tier == PromptSourceTierStanding {
			if revision == "" {
				revision = entry.Revision
			}
			current[entry.SourceID] = entry
		}
	}
	changed := func(id string) bool {
		prior, hadPrior := before[id]
		now, hasNow := current[id]
		if hadPrior != hasNow {
			return true
		}
		if !hasNow {
			return false
		}
		return prior.ContentDigest != now.ContentDigest || prior.Tier != now.Tier
	}

	var out []PromptChangeReceipt
	if previous.SurfaceID != "" && s.SurfaceID != "" && previous.SurfaceID != s.SurfaceID {
		for _, id := range []string{StandingSystemPromptSourceID, StandingToolProceduresSourceID} {
			if !changed(id) {
				continue
			}
			out = append(out, PromptChangeReceipt{
				Kind:     ReceiptStandingDecision,
				Tier:     PromptSourceTierStanding,
				SourceID: id,
				Reason:   string(StandingAuthorityWorkflowSurface),
				Revision: revision,
			})
		}
	}

	if eligible := s.EligibleActivationsSince(previous); len(eligible) > 0 && changed(StandingToolProceduresSourceID) {
		for _, act := range eligible {
			out = append(out, PromptChangeReceipt{
				Kind:      ReceiptStandingDecision,
				Tier:      PromptSourceTierStanding,
				SourceID:  StandingToolProceduresSourceID,
				Reason:    string(StandingAuthorityRequestTools),
				Revision:  revision,
				RequestID: StandingRequestID(act.ID),
			})
		}
	}

	slices.SortFunc(out, func(a, b PromptChangeReceipt) int {
		if c := strings.Compare(a.SourceID, b.SourceID); c != 0 {
			return c
		}
		if c := strings.Compare(a.Reason, b.Reason); c != 0 {
			return c
		}
		return strings.Compare(a.RequestID, b.RequestID)
	})
	return out
}
