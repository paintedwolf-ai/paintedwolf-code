package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// Inspect the live projection after the manager has reported progress but
// before the lane can commit its preparation.
type observedLaneCreation struct {
	workerlane.Workspaces
	created func() error
}

func (o observedLaneCreation) CreateWorkerBranch(ctx context.Context, roots []projectroot.RootRef, activeRootID, viewID string) (*workspace.Binding, workspace.SandboxLayout, error) {
	binding, layout, err := o.Workspaces.CreateWorkerBranch(ctx, roots, activeRootID, viewID)
	if err == nil {
		err = o.created()
	}
	return binding, layout, err
}

func TestRosterShowsOnlyTheLiveLanePreparation(t *testing.T) {
	for _, name := range []string{"finished", "failed"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			var check func(api.WorkerRosterWorkspaceState)
			observed := false
			var failure error
			if name == "failed" {
				failure = errors.New("cannot finish lane creation")
			}
			lane := newAdmittedLane(t, func() error {
				observed = true
				check(api.WorkerRosterWorkspaceStatePreparing)
				return failure
			})
			q := lane.queue
			roster := workerroster.Source{
				Reader: workerops.NewReader(lane.records, q, nil, nil),
				Shown:  workerroster.NewShownQuestions(),
			}
			task, err := q.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "claim first round", err)
			if task == nil || task.ID != "job-1" {
				t.Fatalf("first round task = %+v", task)
			}
			check = func(want api.WorkerRosterWorkspaceState) {
				t.Helper()
				job, found := q.Get(task.ID)
				if !found || (job.WorkspacePreparation != nil) != (want == api.WorkerRosterWorkspaceStatePreparing) {
					t.Fatalf("job = %+v, want workspace %s", job, want)
				}
				board, err := roster.Board(ctx, "coord")
				testutil.FailErr(t, "read board", err)
				rows, _, err := roster.Template(ctx, "coord")
				testutil.FailErr(t, "read roster", err)
				if len(board) != 1 || board[0].LatestJobID != task.ID || board[0].WorkspaceState != want ||
					len(rows) != 1 || rows[0]["workspace_state"] != string(want) {
					t.Errorf("board = %+v, roster = %+v, want workspace %s", board, rows, want)
				}
			}
			_, err = q.Branches.ClaimWorkerBranch(ctx, task.ID)
			if !observed || !errors.Is(err, failure) {
				t.Fatalf("observed preparation = %v, claim error = %v, want %v", observed, err, failure)
			}
			check(api.WorkerRosterWorkspaceStateRetained)
		})
	}
}
