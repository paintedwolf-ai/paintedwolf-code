package workflow

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// In every shipped review loop, each agent of the review lane reviews, also
// where the loop names nobody, and the agent that writes does not.
func TestEveryShippedReviewLoopKnowsItsReviewers(t *testing.T) {
	agents, err := agentdef.LoadEffective()
	testutil.FailErr(t, "load agents", err)
	for id, version := range map[string]string{"options": "1.0.1", "plan": "1.0.1", "security-survey": "2.0.1"} {
		t.Run(id, func(t *testing.T) {
			mgr, _, _, _ := testManager(t)
			run, err := startRun(t.Context(), mgr, "sess-1", id, version)
			testutil.FailErr(t, "start run", err)
			manifest, err := mgr.Resolver.ForRun(t.Context(), run)
			testutil.FailErr(t, "resolve", err)
			loops := 0
			for _, phase := range manifest.PhaseDefs {
				if phase.ReviewLoop != nil {
					loops++
					for _, named := range phase.ReviewLoop.RequiredAgents {
						if !slices.Contains(agentdef.LanesFor(named), agentdef.DispatchLaneReview) {
							t.Errorf("phase %s names %s, which serves no review lane", phase.ID, named)
						}
					}
				}
				for _, agent := range agents {
					want := phase.ReviewLoop != nil && slices.Contains(agent.DispatchLanes, agentdef.DispatchLaneReview)
					got, err := mgr.Fanout.ReviewsInLoop(t.Context(), api.WorkerTask{WorkflowRunID: run.ID, WorkflowPhase: phase.ID, AgentType: agent.ID})
					testutil.FailErr(t, "read the phase", err)
					if got != want {
						t.Errorf("%s in phase %s reviews = %v, want %v", agent.ID, phase.ID, got, want)
					}
				}
			}
			if loops == 0 {
				t.Fatal("the workflow has no review loop")
			}
		})
	}
}
