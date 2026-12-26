package modelcall

import (
	"crypto/sha256"
	"slices"
	"testing"
)

// A load explains a change of the procedures when it is new, its tool was not
// sent before and takes part in them. Only such a question costs an answer.
func TestActivationsExplainAProcedureChangeAndAreJudgedOnlyForOne(t *testing.T) {
	type facts struct{ seen, sentBefore, changed, participates bool }
	for bits := range 1 << 4 {
		f := facts{bits&1 != 0, bits&2 != 0, bits&4 != 0, bits&8 != 0}
		for _, authority := range []StandingDecisionAuthority{StandingAuthorityRequestTools, StandingAuthorityTurnLoad} {
			activation := StandingActivation{ID: 7, Authority: authority, Tools: []string{"task"}}
			procedures := PromptSourceEntry{Tier: PromptSourceTierStanding, SourceID: StandingToolProceduresSourceID}
			before := map[string]PromptSourceEntry{procedures.SourceID: procedures}
			if f.sentBefore {
				before[toolSourceID("task")] = PromptSourceEntry{Tier: PromptSourceTierTools, SourceID: toolSourceID("task")}
			}
			var previous StandingState
			if f.seen {
				previous.Activations = []StandingActivation{activation}
			}
			if f.changed {
				procedures.ContentDigest = sha256.Sum256([]byte("changed"))
			}
			judged := 0
			current := StandingState{Activations: []StandingActivation{activation}, ProcedureTools: func(tools []string) []string {
				judged++
				if !slices.Equal(tools, []string{"task"}) {
					t.Errorf("%+v: judged %v", f, tools)
				}
				if f.participates {
					return tools
				}
				return nil
			}}
			receipts := current.TransitionReceipts(previous, before, []PromptSourceEntry{procedures})
			wantJudged, wantReceipts := 0, 0
			if !f.seen && !f.sentBefore && f.changed {
				wantJudged = 1
				if f.participates {
					wantReceipts = 1
				}
			}
			if judged != wantJudged || len(receipts) != wantReceipts {
				t.Errorf("%+v: judged %d times, want %d; receipts %+v, want %d", f, judged, wantJudged, receipts, wantReceipts)
			}
			for _, receipt := range receipts {
				if receipt.Reason != string(authority) || !receipt.Covers(procedures) {
					t.Errorf("receipt = %+v", receipt)
				}
			}
		}
	}
}
