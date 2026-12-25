package promptsource

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/workflow"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"
	"github.com/lycaon/lycaon/pkg/api"
)

type failingRuns struct {
	runstate.RunsRepository
	err error
}

func (r *failingRuns) ActiveBySession(context.Context, string) (*api.WorkflowRun, error) {
	return nil, r.err
}

// The loop is told that a hold could not be read, not that there is none.
func TestControlReportsUnreadHolds(t *testing.T) {
	runs := &failingRuns{}
	deps := (&Control{
		Approvals:   &workflowruntime.SessionPolicy{Runs: runs},
		Obligations: &workflow.Obligations{Runs: runs},
	}).Build()
	unread := errors.New("store cannot be read")
	for name, held := range map[string]func(context.Context, string) (bool, error){
		"approval":  deps.HumanApprovalAwaiting,
		"host hold": deps.HostObligationHeld,
	} {
		runs.err = unread
		if on, err := held(t.Context(), "session"); on || !errors.Is(err, unread) {
			t.Errorf("unread %s = %v, %v", name, on, err)
		}
		runs.err = nil
		if on, err := held(t.Context(), "session"); on || err != nil {
			t.Errorf("%s of a session without a run = %v, %v", name, on, err)
		}
	}
}
