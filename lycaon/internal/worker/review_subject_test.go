package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDamagedReviewLeavesOtherWorkersRunnable(t *testing.T) {
	for name, subject := range map[string]string{"wrong shape": `["result"]`, "no checkpoint": `{"result_id":"result"}`, "no result": `{"checkpoint_id":"cp"}`, "ordinary read": ""} {
		t.Run(name, func(t *testing.T) {
			f := newWorkerToolsFixture(t)
			ctx, q := t.Context(), f.queue
			insert := func(id, child string) {
				t.Helper()
				testutil.FailErr(t, "insert "+id, q.store.InsertTask(ctx, api.WorkerTask{
					ID: id, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: child,
					AgentType: "repo-researcher", Status: api.WorkerStatusPending, ExecutionTarget: api.ExecutionTargetLocal,
					Prompt: "read", Brief: "read", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
				}))
			}
			insert("first", "child")
			spec := workerrecords.RoundSpec{JobID: "first", ExecutionTarget: "local"}
			if subject != "" {
				spec.ReviewSubject = []byte(subject)
				if _, err := f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "bad"}, f.workerID, spec); !errors.Is(err, workerrecords.ErrInvalidRound) {
					t.Fatalf("invalid review admitted: %v", err)
				}
				spec.ReviewSubject = []byte(`{"result_id":"result","checkpoint_id":"cp"}`)
			}
			_, err := f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "admit"}, f.workerID, spec)
			testutil.FailErr(t, "admit", err)
			if subject != "" {
				_, err = f.db.ExecContext(ctx, `UPDATE worker_rounds SET review_subject_json=? WHERE job_id='first'`, subject)
				testutil.FailErr(t, "damage review", err)
			}
			insert("second", "")
			tasks, err := q.reads.List(ctx, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "list", err)
			if len(tasks) != 2 {
				t.Fatalf("listed %d jobs", len(tasks))
			}
			for _, task := range tasks {
				if (task.Failure != nil) != (task.ID == "first" && subject != "") {
					t.Fatalf("wrong failure for %s: %+v", task.ID, task.Failure)
				}
			}
			replay := accountReplayedReview(ctx, TaskToolDeps{WorkerRecords: f.records}, tools.ToolContext{}, "first")
			req := ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal}
			got, err := q.ClaimNext(ctx, req)
			testutil.FailErr(t, "claim healthy job", err)
			if subject == "" {
				if got.ID != "first" || replay != nil {
					t.Fatalf("ordinary read: %s, %v", got.ID, replay)
				}
				return
			}
			if got.ID != "second" || !errors.Is(replay, workerrecords.ErrReviewSubjectUnreadable) {
				t.Fatalf("claimed %s, replay %v", got.ID, replay)
			}
			cancel := func(ctx context.Context, id string) error {
				return q.Cancel(ctx, id, &api.WorkerResult{Status: "canceled"})
			}
			testutil.FailErr(t, "finish other job", cancel(ctx, got.ID))
			if next, err := q.ClaimNext(ctx, req); next != nil || !errors.Is(err, workerrecords.ErrReviewSubjectUnreadable) {
				t.Fatalf("damaged job claim: %+v %v", next, err)
			}
			if name == "wrong shape" {
				_, err = f.ops.Stop(ctx, f.coord, workerrecords.Op{ID: "stop"}, "surveyor", "stop", cancel)
			} else {
				err = cancel(ctx, "first")
			}
			testutil.FailErr(t, "cancel unreadable job", err)
			if err := workerrecords.CheckBranchRelease(ctx, db.New(f.db), "first"); !errors.Is(err, workerrecords.ErrReviewSubjectUnreadable) {
				t.Fatalf("release with damaged subject: %v", err)
			}
			pending, err := q.reads.ListPendingOutcomes(ctx)
			testutil.FailErr(t, "read both outcomes", err)
			if len(pending) != 2 || pending[0].Status != api.WorkerStatusCanceled || pending[1].Status != api.WorkerStatusCanceled {
				t.Fatalf("pending outcomes %+v", pending)
			}
		})
	}
}
