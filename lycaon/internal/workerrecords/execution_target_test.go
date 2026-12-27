package workerrecords_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// A round admits every declared execution target and refuses any other.
func TestRoundsAdmitOnlyDeclaredExecutionTargets(t *testing.T) {
	f := newFixture(t)
	targets := append(api.AllExecutionTargetValues(), api.ExecutionTarget("undeclared"))
	for i, target := range targets {
		child, job := fmt.Sprintf("child-target-%d", i), fmt.Sprintf("job-target-%d", i)
		f.childActor(t, child)
		w := f.createWorker(t, "create-target-"+child, workerrecords.WorkerSpec{Name: child, ChildSessionID: child})
		f.insertJob(t, job, coordSession, child, "running")
		_, err := f.store.AdmitRound(t.Context(), f.coord, op("admit-"+job), w.WorkerID, workerrecords.RoundSpec{JobID: job, ExecutionTarget: string(target)})
		if i < len(targets)-1 {
			testutil.FailErr(t, "admit declared target "+string(target), err)
			continue
		}
		wantErr(t, "undeclared execution target", err, workerrecords.ErrInvalidRound)
	}
}

func TestReviewAdmissionRejectsIncompleteSubjectsBeforeJobInsertion(t *testing.T) {
	f := newFixture(t)
	f.childActor(t, "reviewer")
	w := f.createWorker(t, "create-reviewer", workerrecords.WorkerSpec{Name: "reviewer", ChildSessionID: "reviewer"})
	for i, raw := range []string{"{", "null", "{}", `{"result_id":"result"}`, `{"checkpoint_id":"checkpoint"}`} {
		job := fmt.Sprintf("review-%d", i)
		spec := workerrecords.RoundSpec{JobID: job, ExecutionTarget: "local", ReviewSubject: []byte(raw)}
		_, _, err := f.store.StartWorkerRound(t.Context(), workerrecords.StartWorkerRequest{
			Actor:            f.coord,
			WorkerOp:         op("create-" + job),
			RoundOp:          op("start-" + job),
			ReviewOp:         op("review-" + job),
			ExistingWorkerID: w.WorkerID,
			RoundSpec:        spec,
			InsertJob: func(context.Context, *sql.Tx) error {
				t.Fatalf("inserted job for unreadable subject %s", raw)
				return nil
			},
		})
		wantErr(t, "transactional round", err, workerrecords.ErrInvalidRound)
		wantErr(t, "transactional subject", err, workerrecords.ErrReviewSubjectUnreadable)
		f.insertJob(t, job, coordSession, "reviewer", "running")
		_, err = f.store.AdmitRound(t.Context(), f.coord, op("admit-"+job), w.WorkerID, spec)
		wantErr(t, "existing job", err, workerrecords.ErrInvalidRound)
		wantErr(t, "existing subject", err, workerrecords.ErrReviewSubjectUnreadable)
	}
}
