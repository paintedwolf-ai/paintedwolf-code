// Package workerseed starts workers for tests the way the product does.
package workerseed

import (
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Sent names a worker and the job of the round it was sent.
type Sent struct {
	WorkerID string
	JobID    string
}

// Send records a worker for task and sends its first round. The task names an
// existing parent chat.
func Send(t testing.TB, database db.ReadHandle, queue *worker.SQLQueue, task api.WorkerTask) Sent {
	t.Helper()
	if task.ID == "" {
		task.ID = uuid.NewString()
	}
	receipt, err := workerrecords.New(database).CreateWorker(t.Context(), coordinator(task), workerrecords.Op{ID: "seed-worker:" + task.ID}, workerrecords.WorkerSpec{
		Name: task.WorkerName, AgentType: task.AgentType, ScopeMode: string(task.EffectiveScope().Mode), Charter: api.WorkerTaskCharter{Goal: task.Brief},
		WorkflowRunID: task.WorkflowRunID, WorkflowPhase: task.WorkflowPhase, WorkflowWorkID: task.WorkflowWorkID,
	})
	testutil.FailErr(t, "record worker", err)
	return SendNext(t, database, queue, receipt.WorkerID, task)
}

// SendNext sends a recorded worker its next round.
func SendNext(t testing.TB, database db.ReadHandle, queue *worker.SQLQueue, workerID string, task api.WorkerTask) Sent {
	t.Helper()
	if task.ID == "" {
		task.ID = uuid.NewString()
	}
	if task.ExecutionTarget == "" {
		task.ExecutionTarget = api.ExecutionTargetLocal
	}
	if task.ProjectID == "" {
		parent, err := sessionstore.NewSQL(database).Sessions.Get(t.Context(), task.ParentSessionID)
		testutil.FailErr(t, "read parent chat", err)
		task.ProjectID = parent.ProjectID
	}
	sent, err := worker.SendRound(t.Context(), queue, workerrecords.New(database), task, worker.RoundAdmission{
		Actor: coordinator(task), Op: workerrecords.Op{ID: "seed-round:" + task.ID}, WorkerID: workerID,
		Spec: workerrecords.RoundSpec{ExecutionTarget: string(task.ExecutionTarget)},
	}, nil)
	testutil.FailErr(t, "send worker round", err)
	return Sent{WorkerID: workerID, JobID: sent.JobID}
}

// Claim starts a sent job the way a local executor does. It fails when another
// job is claimed first.
func Claim(t testing.TB, queue *worker.SQLQueue, jobID string) *api.WorkerTask {
	t.Helper()
	claimed, err := queue.ClaimNext(t.Context(), worker.ClaimRequest{ClaimedBy: "seed", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim worker job", err)
	if claimed == nil || claimed.ID != jobID {
		t.Fatalf("claimed %+v, want job %s", claimed, jobID)
	}
	return claimed
}

// OpenChat creates the chat that runs a sent job and binds it, as the executor
// does.
func OpenChat(t testing.TB, database db.ReadHandle, queue *worker.SQLQueue, jobID string) *api.Session {
	t.Helper()
	task, found := worker.NewSQLServices(database, 1).Tasks.Get(jobID)
	if !found {
		t.Fatalf("worker job %s missing", jobID)
	}
	sessions := sessionstore.NewSQL(database).Sessions
	parent, err := sessions.Get(t.Context(), task.ParentSessionID)
	testutil.FailErr(t, "read parent chat", err)
	child, err := sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{
		AgentType: task.AgentType, Prompt: task.Prompt, Files: task.Files, WorkerJobID: task.ID,
	})
	testutil.FailErr(t, "open worker chat", err)
	testutil.FailErr(t, "bind worker chat", queue.SetChildSessionID(t.Context(), task.ID, child.ID))
	return child
}

func coordinator(task api.WorkerTask) workerrecords.Actor {
	return workerrecords.Actor{SessionID: task.ParentSessionID, Role: workerrecords.RoleCoordinator, PrincipalID: task.ParentSessionID}
}
