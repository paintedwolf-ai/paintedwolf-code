package workflow

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// In every shipped review loop the agents it names review, somebody reviews also
// where it names nobody, and no agent that writes does. Nobody reviews elsewhere.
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
				var named []string
				if loop := phase.ReviewLoop; loop != nil {
					loops++
					named = slices.Concat(loop.RequiredAgents, loop.IfSpawnable, loop.CoverageReviewers)
				}
				reviewers := 0
				for _, agent := range agents {
					reviews, err := mgr.Fanout.ReviewsInLoop(t.Context(), api.WorkerTask{WorkflowRunID: run.ID, WorkflowPhase: phase.ID, AgentType: agent.ID})
					testutil.FailErr(t, "read the phase", err)
					writes := agent.ID == "implementer" || slices.Contains(agent.Capabilities, agentdef.CapabilityWrite)
					if reviews {
						reviewers++
					}
					if reviews && (phase.ReviewLoop == nil || writes) || !reviews && slices.Contains(named, agent.ID) {
						t.Errorf("%s in phase %s reviews = %v", agent.ID, phase.ID, reviews)
					}
				}
				if phase.ReviewLoop != nil && reviewers == 0 {
					t.Errorf("nobody reviews in phase %s", phase.ID)
				}
			}
			if loops == 0 {
				t.Fatal("the workflow has no review loop")
			}
		})
	}
}
