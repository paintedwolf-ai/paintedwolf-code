package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workermessaging"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type frameFailures struct {
	discardOutcomeRecorder
	jobs []string
}

func (d *frameFailures) OnWorkerFailed(_ context.Context, id string, _ error) error {
	d.jobs = append(d.jobs, id)
	return nil
}

func TestWorkerFrameDamageSettlesOnce(t *testing.T) {
	for _, restart := range []bool{false, true} {
		for _, reported := range []bool{false, true} {
			t.Run(fmt.Sprintf("restart=%t/reported=%t", restart, reported), func(t *testing.T) {
				lane := newClaimedLane(t)
				ctx := t.Context()
				q, task := lane.queue, lane.first
				child := &api.Session{ID: "child", ParentSessionID: lane.coord.SessionID}
				messages := workermessaging.Delivery{Records: lane.records}
				if _, ok, err := messages.RoundFrame(ctx, child); err != nil || !ok {
					t.Fatalf("first frame ok=%t error=%v", ok, err)
				}
				if reported {
					acceptReport(t, q, task.ID, child.ID)
				}
				_, err := q.db.ExecContext(ctx, "UPDATE workers SET criteria_json='[null]' WHERE id=?", lane.workerID)
				testutil.FailErr(t, "damage instructions", err)
				if restart {
					messages.Records = workerrecords.New(q.db)
				}
				read := func() workeroutcomes.ParentReading {
					t.Helper()
					r, err := workeroutcomes.ReadParent(ctx, workeroutcomes.ReadParentRequest{ProjectID: task.ProjectID, CoordinatorSessionID: lane.coord.SessionID, WorkerEnabled: true, Ledger: q, BoundedLedger: q.ParentReads, Facts: workeroutcomes.WorkerFactsPort{Records: messages.Records}})
					testutil.FailErr(t, "parent wait", err)
					return r
				}
				if wait := read().WholeSetWait(""); wait.Satisfied || wait.InterruptReason != workeroutcomes.WaitInterruptNone {
					t.Fatalf("running damaged: %+v", wait)
				}
				frame, ok, err := messages.RoundFrame(ctx, child)
				var damage *workerrecords.InstructionDamage
				if ok || !errors.As(err, &damage) || damage.WorkerID != lane.workerID || frame.Ordinal != 0 {
					t.Fatalf("next frame=%+v ok=%v err=%v", frame, ok, err)
				}
				recorder := &frameFailures{}
				calls := 0
				frameErr := err
				poller := NewLocalWorkerPoller(q, scriptedExecutor{run: func() (api.WorkerResult, error) {
					calls++
					return api.WorkerResult{}, fmt.Errorf("assemble: %w", frameErr)
				}}, DefaultWorkersConfig(), recorder)
				poller.execute(ctx, task)
				if calls != 1 {
					t.Fatalf("execution count %d", calls)
				}
				testutil.FailErr(t, "pending delivery", poller.settlePending(ctx))
				final, found, err := q.ReadTask(ctx, task.ID)
				testutil.FailErr(t, "failed job", err)
				if !found || final.Status != api.WorkerStatusFailed || final.Error == "" || len(recorder.jobs) != 1 || recorder.jobs[0] != task.ID {
					t.Fatalf("job=%+v failures=%v", final, recorder.jobs)
				}
				r := read()
				if !r.WholeSetWait("").Satisfied || len(r.Workers) != 1 || r.Workers[0].State != workerstate.Recovering || r.Workers[0].Reason != workerstate.ReasonUnreadable || r.Workers[0].DeliveryOutstanding {
					t.Fatalf("after settlement=%+v", r)
				}
				rounds, err := messages.Records.Rounds(ctx, lane.coord, lane.workerID)
				testutil.FailErr(t, "history", err)
				if len(rounds) != 1 || rounds[0].SettledAt == "" || rounds[0].CheckpointID == "" {
					t.Fatalf("rounds=%+v", rounds)
				}
				content, err := os.ReadFile(filepath.Join(task.WorkspaceRoot, "notes.txt"))
				if err != nil || string(content) != "found the encoder\n" {
					t.Fatalf("work lost: %q %v", content, err)
				}
			})
		}
	}
}
