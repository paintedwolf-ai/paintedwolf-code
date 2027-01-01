package workflow

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// A shipped review loop knows its reviewers, whether or not it binds them to a
// subject.
func TestEveryShippedReviewLoopKnowsItsReviewers(t *testing.T) {
	for id, version := range map[string]string{"options": "1.0.1", "plan": "1.0.1", "security-survey": "2.0.1"} {
		t.Run(id, func(t *testing.T) {
			mgr, _, _, _ := testManager(t)
			run, err := startRun(t.Context(), mgr, "sess-1", id, version)
			testutil.FailErr(t, "start run", err)
			manifest, err := mgr.Resolver.ForRun(t.Context(), run)
			testutil.FailErr(t, "resolve", err)
			loops := 0
			for _, phaseID := range manifest.Phases {
				phase, _ := manifest.PhaseByID(phaseID)
				var reviewers []string
				if loop := phase.ReviewLoop; loop != nil {
					loops++
					reviewers = runstate.DedupeReviewAgents(loop.RequiredAgents, loop.IfSpawnable, loop.CoverageReviewers)
				}
				for _, agent := range append(slices.Clone(reviewers), "implementer") {
					got, err := mgr.Fanout.ReviewsInLoop(t.Context(), api.WorkerTask{WorkflowRunID: run.ID, WorkflowPhase: phaseID, AgentType: agent})
					testutil.FailErr(t, "read the phase", err)
					if want := slices.Contains(reviewers, agent); got != want {
						t.Errorf("%s in phase %s reviews = %v, want %v", agent, phaseID, got, want)
					}
				}
			}
			if loops == 0 {
				t.Fatal("the workflow has no review loop")
			}
		})
	}
}
