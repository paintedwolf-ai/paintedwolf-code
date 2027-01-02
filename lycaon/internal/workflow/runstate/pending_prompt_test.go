package runstate

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestAPhasePostsNoCardForTheCoordinatorsQuestion(t *testing.T) {
	run := &api.WorkflowRun{ID: "run"}
	for name, pend := range map[string]func(map[string]any, string) map[string]any{
		"text": func(v map[string]any, id string) map[string]any { return SetFeedbackPending(v, id, "How many?") },
		"choice": func(v map[string]any, id string) map[string]any {
			return SetDecisionPending(v, id, "How many?", []string{"2", "4"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			vars := SetCoordinatorAsk(pend(map[string]any{}, "ask"), CoordinatorAsk{
				ID: "ask", RunID: run.ID, Prompt: "How many?", ResponseType: api.FeedbackResponseText, State: CoordinatorAskPending,
			})
			if _, card := StampPendingAnnouncement(run, vars); card != nil {
				t.Fatalf("posted %+v", card.WorkflowFeedback)
			}
			_, card := StampPendingAnnouncement(run, pend(vars, "phase"))
			if card == nil || card.WorkflowFeedback.PhaseID != "phase" {
				t.Fatalf("the question of the phase has no card: %+v", card)
			}
		})
	}
}
