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
			var offered []PromptSourceEntry
			if f.sentBefore {
				task := PromptSourceEntry{Tier: PromptSourceTierTools, SourceID: toolSourceID("task")}
				before[task.SourceID] = task
				offered = append(offered, task)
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
			receipts := current.TransitionReceipts(previous, before, append(offered, procedures))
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

// Tools that leave the offer explain a change of the procedures; so do joining
// tools that take part in them. An unchanged offer explains none.
func TestOfferChangesExplainAProcedureChange(t *testing.T) {
	tool := func(name string) PromptSourceEntry {
		return PromptSourceEntry{Tier: PromptSourceTierTools, SourceID: toolSourceID(name)}
	}
	was := PromptSourceEntry{Tier: PromptSourceTierStanding, SourceID: StandingToolProceduresSourceID}
	now := was
	now.ContentDigest = sha256.Sum256([]byte("changed"))
	state := StandingState{ProcedureTools: func(tools []string) []string {
		return slices.DeleteFunc(slices.Clone(tools), func(name string) bool { return name == "unrelated" })
	}}
	for name, tc := range map[string]struct {
		before, after []string
		want          string
	}{
		"left":             {before: []string{"command", "worker_history"}, after: []string{"command"}, want: "worker_history"},
		"joined":           {before: []string{"command"}, after: []string{"command", "worker_history"}, want: "worker_history"},
		"unrelated joined": {before: []string{"command"}, after: []string{"command", "unrelated"}},
		"unchanged":        {before: []string{"command"}, after: []string{"command"}},
	} {
		before := map[string]PromptSourceEntry{was.SourceID: was}
		for _, tool := range tc.before {
			before[toolSourceID(tool)] = PromptSourceEntry{Tier: PromptSourceTierTools, SourceID: toolSourceID(tool)}
		}
		after := []PromptSourceEntry{now}
		for _, name := range tc.after {
			after = append(after, tool(name))
		}
		receipts := state.TransitionReceipts(StandingState{}, before, after)
		if tc.want == "" {
			if len(receipts) != 0 {
				t.Errorf("%s: receipts = %+v", name, receipts)
			}
			continue
		}
		if len(receipts) != 1 || receipts[0].RequestID != tc.want || !receipts[0].Covers(now) {
			t.Errorf("%s: receipts = %+v", name, receipts)
		}
	}
}

// Only a changed input explains a changed standing row; the same inputs with
// another text stay unexplained.
func TestStandingInputsExplainOnlyTheirOwnChange(t *testing.T) {
	was := PromptSourceEntry{Tier: PromptSourceTierStanding, SourceID: StandingSystemPromptSourceID, Inputs: map[string]string{"roster": "a", "mode": "b"}}
	now := was
	now.ContentDigest = sha256.Sum256([]byte("changed"))
	before := map[string]PromptSourceEntry{was.SourceID: was}
	if got := (StandingState{}).TransitionReceipts(StandingState{}, before, []PromptSourceEntry{now}); len(got) != 0 {
		t.Fatalf("the same inputs explained a change: %+v", got)
	}
	now.Inputs = map[string]string{"roster": "c", "mode": "b"}
	got := StandingState{}.TransitionReceipts(StandingState{}, before, []PromptSourceEntry{now})
	if len(got) != 1 || got[0].RequestID != "roster" || !got[0].Covers(now) {
		t.Fatalf("receipts = %+v", got)
	}
}
