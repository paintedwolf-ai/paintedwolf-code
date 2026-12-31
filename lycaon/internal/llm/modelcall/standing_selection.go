package modelcall

import (
	"fmt"
	"slices"
	"strings"
)

// StandingActivation is one event that loaded tools which still stand in the
// session, with the authority that decided it.
type StandingActivation struct {
	ID        uint64
	Authority StandingDecisionAuthority
	Tools     []string
}

// RequestID identifies the activation in a change receipt.
func (a StandingActivation) RequestID() string {
	return fmt.Sprintf("%s:%d", a.Authority, a.ID)
}

// StandingState carries the typed standing-prefix decision facts for one
// request before provider dispatch. Adjacent dispatched StandingState values
// are compared at dispatch time so discarded or retried plans neither consume
// an activation nor advance the baseline surface.
type StandingState struct {
	SurfaceID   string
	Activations []StandingActivation
	// ProcedureTools lists which of tools take part in the procedures this
	// request sends. It renders them, so only an unexplained change asks.
	ProcedureTools func(tools []string) []string
}

// Clone returns an independent copy of s suitable for request detachment.
func (s StandingState) Clone() StandingState {
	out := s
	out.Activations = slices.Clone(s.Activations)
	for i, act := range out.Activations {
		out.Activations[i].Tools = slices.Clone(act.Tools)
	}
	return out
}

// Baseline is what a later request compares itself with.
func (s StandingState) Baseline() StandingState {
	out := s.Clone()
	out.ProcedureTools = nil
	return out
}

// EligibleActivationsSince returns the activations previous did not have that
// brought a tool taking part in the procedures. A tool among the sources sent
// before was there without the activation, which then explains no change.
func (s StandingState) EligibleActivationsSince(previous StandingState, before map[string]PromptSourceEntry) []StandingActivation {
	seen := make(map[uint64]bool, len(previous.Activations))
	for _, act := range previous.Activations {
		seen[act.ID] = true
	}
	brought := func(tool string) bool {
		_, sent := before[toolSourceID(tool)]
		return !sent
	}
	var added []string
	var fresh []StandingActivation
	for _, act := range s.Activations {
		if act.ID == 0 || seen[act.ID] || !slices.ContainsFunc(act.Tools, brought) {
			continue
		}
		fresh = append(fresh, act)
		for _, tool := range act.Tools {
			if brought(tool) {
				added = append(added, tool)
			}
		}
	}
	if len(added) == 0 || s.ProcedureTools == nil {
		return nil
	}
	taking := s.ProcedureTools(added)
	return slices.DeleteFunc(fresh, func(act StandingActivation) bool {
		return !slices.ContainsFunc(act.Tools, func(tool string) bool { return slices.Contains(taking, tool) })
	})
}

// TransitionReceipts binds standing-prefix decision facts to two actual
// dispatches. A discarded or failed plan never advances the baseline, and
// coincident workflow surface transitions and eligible activations are both
// preserved.
func (s StandingState) TransitionReceipts(previous StandingState, before map[string]PromptSourceEntry, after []PromptSourceEntry) []PromptChangeReceipt {
	if len(before) == 0 {
		return nil
	}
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

	if changed(StandingToolProceduresSourceID) {
		for _, act := range s.EligibleActivationsSince(previous, before) {
			out = append(out, PromptChangeReceipt{
				Kind:      ReceiptStandingDecision,
				Tier:      PromptSourceTierStanding,
				SourceID:  StandingToolProceduresSourceID,
				Reason:    string(act.Authority),
				Revision:  revision,
				RequestID: act.RequestID(),
			})
		}
	}

	explained := func(id string) bool {
		return slices.ContainsFunc(out, func(r PromptChangeReceipt) bool { return r.SourceID == id })
	}
	if changed(StandingToolProceduresSourceID) && !explained(StandingToolProceduresSourceID) {
		if moved := s.offerChange(before, after); len(moved) > 0 {
			out = append(out, PromptChangeReceipt{
				Kind:      ReceiptStandingDecision,
				Tier:      PromptSourceTierStanding,
				SourceID:  StandingToolProceduresSourceID,
				Reason:    string(StandingAuthorityToolOffer),
				Revision:  revision,
				RequestID: strings.Join(moved, ","),
			})
		}
	}
	for id, now := range current {
		if !changed(id) || explained(id) {
			continue
		}
		if moved := changedInputs(before[id].Inputs, now.Inputs); len(moved) > 0 {
			out = append(out, PromptChangeReceipt{
				Kind:      ReceiptStandingDecision,
				Tier:      PromptSourceTierStanding,
				SourceID:  id,
				Reason:    string(StandingAuthorityInputs),
				Revision:  revision,
				RequestID: strings.Join(moved, ","),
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

// offerChange names the tools that joined or left the offer and can have moved
// the procedures. A tool that left is no longer offered to the reader who
// judges participation, so its leaving counts as such.
func (s StandingState) offerChange(before map[string]PromptSourceEntry, after []PromptSourceEntry) []string {
	offered := make(map[string]bool)
	var joined, moved []string
	for _, entry := range after {
		if entry.Tier != PromptSourceTierTools {
			continue
		}
		offered[entry.SourceID] = true
		if _, sent := before[entry.SourceID]; !sent {
			joined = append(joined, toolSourceName(entry.SourceID))
		}
	}
	for id, entry := range before {
		if entry.Tier == PromptSourceTierTools && !offered[id] {
			moved = append(moved, toolSourceName(id))
		}
	}
	if len(joined) > 0 && s.ProcedureTools != nil {
		moved = append(moved, s.ProcedureTools(joined)...)
	}
	slices.Sort(moved)
	return slices.Compact(moved)
}

// changedInputs names, sorted, the inputs whose digest differs.
func changedInputs(before, after map[string]string) []string {
	var moved []string
	for name, digest := range after {
		if before[name] != digest {
			moved = append(moved, name)
		}
	}
	for name := range before {
		if _, still := after[name]; !still {
			moved = append(moved, name)
		}
	}
	slices.Sort(moved)
	return moved
}
