package guard

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestWaitVisibilitySessionRows27To36Fixture replays rows 27-36 from the BR08
// incident: row 32's update was published as row 33, so the wait at row 35 is
// not refused on either stored rows or FilterPromptHistory. With row 33 absent
// (withheld), the wait at row 35 is still refused.
func TestWaitVisibilitySessionRows27To36Fixture(t *testing.T) {
	t.Parallel()
	call := func(id, name string) []api.ToolCall { return []api.ToolCall{{ID: id, Name: name}} }
	user := api.Message{ID: "u", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "build it"}
	c27 := api.Message{ID: "a27", Role: api.MessageRoleAssistant, Content: "The research worker finished. I'll download the books.", ToolCalls: call("c-command", "command")}
	t28 := api.Message{ID: "t28", Role: api.MessageRoleTool, Content: "ok", ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "c-command"}}
	c32 := api.Message{ID: "a32", Role: api.MessageRoleAssistant, Content: "The coordinator can't create Books/ [command#1], so I'll delegate.", ToolCalls: call("c-start", "command")}
	n33 := api.Message{ID: api.MidTurnNoteID("a32"), Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: "The coordinator can't create Books/ command#1, so I'll delegate."}
	t34 := api.Message{ID: "t34", Role: api.MessageRoleTool, Content: "ok", ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "c-start"}}
	c35 := api.Message{ID: "a35", Role: api.MessageRoleAssistant, ToolCalls: parked("c-wait")}

	sess := &api.Session{ID: "coordinator", Posture: api.SessionPostureBuild}

	t.Run("published note allows wait at row 35", func(t *testing.T) {
		t.Parallel()
		stored := []api.Message{user, c27, t28, c32, n33, t34, c35}
		projected := api.FilterPromptHistory(stored)

		gotStored := DeriveWaitVisibility(t.Context(), stored)
		gotProjected := DeriveWaitVisibility(t.Context(), projected)
		if gotStored != gotProjected {
			t.Fatalf("I9 violated: stored=%+v projected=%+v", gotStored, gotProjected)
		}
		if gotProjected.Pending() {
			t.Fatalf("wait at row 35 should not be pending after published note: %+v", gotProjected)
		}
		gc := oar.NewGuardContext()
		ObserveWaitVisibility(t.Context(), sess, projected, "command", parkingArgs, true, gc)
		if oartest.EvaluateHasCode(t, gc, oar.AnchorCoordinatorPreInvoke, policycode.WaitHiddenText.String()) {
			t.Fatal("wait at row 35 must not be refused after published note")
		}
	})

	t.Run("withheld update still refuses wait at row 35", func(t *testing.T) {
		t.Parallel()
		stored := []api.Message{user, c27, t28, c32, t34, c35}
		projected := api.FilterPromptHistory(stored)

		gotStored := DeriveWaitVisibility(t.Context(), stored)
		gotProjected := DeriveWaitVisibility(t.Context(), projected)
		if gotStored != gotProjected {
			t.Fatalf("I9 violated: stored=%+v projected=%+v", gotStored, gotProjected)
		}
		if !gotProjected.Pending() || !gotProjected.CitationAttempted {
			t.Fatalf("expected pending visibility debt for withheld update: %+v", gotProjected)
		}
		gc := oar.NewGuardContext()
		ObserveWaitVisibility(t.Context(), sess, projected, "command", parkingArgs, true, gc)
		if !oartest.EvaluateHasCode(t, gc, oar.AnchorCoordinatorPreInvoke, policycode.WaitHiddenText.String()) {
			t.Fatal("wait at row 35 must still be refused when update was withheld")
		}
	})
}

// TestDeriveWaitVisibilityMatchesStoredRowsProperty proves invariant I9 over
// generated intent windows of carriers, derived notes, tool results, and waits:
// DeriveWaitVisibility on FilterPromptHistory(stored) equals
// DeriveWaitVisibility on stored.
func TestDeriveWaitVisibilityMatchesStoredRowsProperty(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(9, 20261206))
	for trial := range 200 {
		stored := generateVisibilityIntentWindow(t.Context(), rng, trial)
		projected := api.FilterPromptHistory(stored)
		want := DeriveWaitVisibility(t.Context(), stored)
		got := DeriveWaitVisibility(t.Context(), projected)
		if got != want {
			t.Fatalf("trial %d: I9 violated: DeriveWaitVisibility(t.Context(), projected)=%+v != DeriveWaitVisibility(t.Context(), stored)=%+v\nstored=%+v\nprojected=%+v",
				trial, got, want, stored, projected)
		}
	}
}

func generateVisibilityIntentWindow(ctx context.Context, rng *rand.Rand, trial int) []api.Message {
	msgs := []api.Message{
		{ID: fmt.Sprintf("u-%d", trial), Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "build it"},
	}
	steps := 1 + rng.IntN(8)
	for step := range steps {
		cid := fmt.Sprintf("c-%d-%d", trial, step)
		tcid := fmt.Sprintf("tc-%d-%d", trial, step)
		isWait := rng.IntN(3) == 0
		tool := []string{"command", "read"}[rng.IntN(2)]
		calls := []api.ToolCall{{ID: tcid, Name: tool}}
		if isWait {
			tool, calls = "command", parked(tcid)
		}
		hasText := rng.IntN(2) == 0
		content := ""
		if hasText {
			if rng.IntN(2) == 0 {
				content = fmt.Sprintf("Step %d update [read#%d].", step, step+1)
			} else {
				content = fmt.Sprintf("Step %d update without citation.", step)
			}
		}
		msgs = append(msgs, api.Message{
			ID:        cid,
			Role:      api.MessageRoleAssistant,
			Content:   content,
			ToolCalls: calls,
		})
		published := hasText && rng.IntN(2) == 0
		if published {
			msgs = append(msgs, api.Message{
				ID:      api.MidTurnNoteID(cid),
				Role:    api.MessageRoleAssistant,
				Kind:    api.MessageKindAgentNote,
				Content: content,
			})
		}
		tr := &api.ToolResult{Tool: tool, ToolCallID: tcid}
		// A wait can only be refused for visibility when no note was just published.
		if isWait && !published && DeriveWaitVisibility(ctx, msgs).Pending() {
			tr.Outcome = api.ToolResultOutcomeRejected
			tr.Codes = []string{policycode.WaitHiddenText.String()}
		}
		msgs = append(msgs, api.Message{
			ID:         fmt.Sprintf("tr-%d-%d", trial, step),
			Role:       api.MessageRoleTool,
			Content:    "ok",
			ToolResult: tr,
		})
	}
	// Trailing wait call about to be checked by BeforeToolRun.
	msgs = append(msgs, api.Message{
		ID:        fmt.Sprintf("c-wait-%d", trial),
		Role:      api.MessageRoleAssistant,
		ToolCalls: parked(fmt.Sprintf("tc-wait-%d", trial)),
	})
	return msgs
}
