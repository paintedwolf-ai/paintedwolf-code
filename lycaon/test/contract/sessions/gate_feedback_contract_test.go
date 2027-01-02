package contract

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// A gate that the coordinator can settle is named under a tool result with that
// gate's own feedback. The result keeps its outcome.
func TestActionableGatesAreNamedWithTheirFeedback(t *testing.T) {
	t.Parallel()
	hintCfg, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "load hint registry", err)
	catalog, err := feedback.LoadGateFeedbackCatalog()
	contractcheck.FailErr(t, "LoadGateFeedbackCatalog", err)
	if len(catalog.GateIDs()) == 0 {
		t.Fatal("no gate feedback keys loaded")
	}
	enricher := guidance.NewToolOutputEnricher(hintCfg, catalog, nil)
	for _, gateID := range catalog.GateIDs() {
		t.Run(gateID, func(t *testing.T) {
			t.Parallel()
			wf := feedback.WorkflowEvaluationContext{
				WorkflowID: "plan", CurrentPhase: "execute", FailedLeaves: []string{gateID}, RunActive: true,
			}
			res := enricher.Enrich(t.Context(), guidance.EnrichInput{
				SessionID: gateID, Session: &api.Session{ID: gateID, Posture: api.SessionPostureSpec},
				Tool: "command", Output: "done", Workflow: wf,
			})
			if res.Facts.Resolution() != api.ToolResultOutcomeCompleted {
				t.Fatalf("outcome = %q", res.Facts.Outcome)
			}
			named := res.Facts.HasCode(policycode.WorkflowGateBlocked)
			if len(feedback.ActionableFailedLeaves([]string{gateID})) == 0 {
				if named {
					t.Fatalf("gate %s is not the coordinator's to settle", gateID)
				}
				return
			}
			own, err := catalog.RenderGateFeedback(t.Context(), gateID, feedback.GateFeedbackContext(wf, feedback.PlanStubGateExtras("")))
			contractcheck.FailErr(t, "RenderGateFeedback", err)
			if !named || own == "" || !strings.Contains(res.Facts.HostNote, own) {
				t.Fatalf("result does not carry the feedback of %s", gateID)
			}
		})
	}
}
