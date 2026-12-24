package workerruntime

import (
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// A round that the end of the engine interrupts goes on with every file it had
// written, also over several ends and in a view that each of them takes away.
func TestAHandedBackRoundGoesOnWithItsFiles(t *testing.T) {
	for name, selector := range map[string]func() *adapter.Selector{"mounted": mountedSelector, "copied": materializedSelector} {
		t.Run(name, func(t *testing.T) {
			w := newLaneWorkerIn(t, selector())
			round := w.startRound("job-1")
			for _, content := range []string{"before the first end\n", "before the second end\n"} {
				if name == "mounted" {
					mutate(t, w.liveView(round.WorkspaceRoot), content)
					w.recordConnection(round.WorkspaceRoot)
				} else {
					writeTreeFile(t, round.WorkspaceRoot, "app.txt", content)
				}
				won, err := w.engine.Queue.HandBack(t.Context(), round)
				testutil.FailErr(t, "hand the round back", err)
				if !won {
					t.Fatal("the round was not handed back")
				}

				w.selector = selector()
				w.boot()
				w.bindRecords()
				testutil.FailErr(t, "start again", w.engine.RecoverWorkerViews(t.Context()))
				claimed, err := w.engine.Queue.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "next", ExecutionTarget: api.ExecutionTargetLocal})
				testutil.FailErr(t, "claim again", err)
				if claimed.ID != round.ID {
					t.Fatalf("claimed %s", claimed.ID)
				}
				round, err = w.engine.Queue.Branches.ClaimWorkerBranch(t.Context(), claimed.ID)
				testutil.FailErr(t, "claim its workspace", err)
				if got := w.readBranch(round.WorkspaceRoot, "app.txt"); got != content {
					t.Fatalf("the round goes on with %q, want %q", got, content)
				}
			}
		})
	}
}

// Without a checkpoint of its files a round in a view is not handed back: it
// stays claimed, as after a crash. A copied workspace needs none.
func TestARoundWhoseFilesCannotBeKeptIsNotHandedBack(t *testing.T) {
	for name, tc := range map[string]struct {
		selector func() *adapter.Selector
		want     api.WorkerStatus
	}{
		"mounted": {mountedSelector, api.WorkerStatusRunning},
		"copied":  {materializedSelector, api.WorkerStatusPending},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEngineFixture(t)
			f.selector = tc.selector()
			f.losePublications()
			w := f.newLaneWorker()
			round := w.startRound("job-1")
			if name == "mounted" {
				mutate(t, w.liveView(round.WorkspaceRoot), "edit\n")
			}
			won, err := w.engine.Queue.HandBack(t.Context(), round)
			if handedBack := tc.want == api.WorkerStatusPending; won != handedBack || (err == nil) != handedBack {
				t.Fatalf("handed back %v, %v", won, err)
			}
			if job, _ := w.engine.Queue.Get(round.ID); job.Status != tc.want {
				t.Fatalf("the job is %s, want %s", job.Status, tc.want)
			}
		})
	}
}
