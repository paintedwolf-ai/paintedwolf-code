// Package workerseed starts workers for tests the way the product does.
package workerseed

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

var parkedOn = awaitstore.Condition{Kind: "process_done", Handles: []string{"seeded-command"}}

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

// SendNext sends a recorded worker its next round. The task works in the
// project's primary folder unless it names another.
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
	if task.WorkspacePath == "" {
		root, err := db.New(database).GetPrimaryProjectRoot(t.Context(), task.ProjectID)
		if !errors.Is(err, sql.ErrNoRows) {
			testutil.FailErr(t, "read project folder", err)
			task.WorkspaceRootID, task.WorkspacePath = root.ID, root.Path
		}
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

// Finish settles a claimed job with result and returns the round it settled.
func Finish(t testing.TB, database db.ReadHandle, queue *worker.SQLQueue, claimed *api.WorkerTask, result api.WorkerResult) workerrecords.Round {
	t.Helper()
	won, err := queue.Complete(t.Context(), claimed, result)
	requireWon(t, "complete worker job", won, err)
	return settledRound(t, database, claimed)
}

// FinishWithChanges settles a claimed job whose round published checkpointID,
// for tests that keep no worker tree to publish one from.
func FinishWithChanges(t testing.TB, database db.ReadHandle, claimed *api.WorkerTask, result api.WorkerResult, checkpointID string) workerrecords.Round {
	t.Helper()
	completion, err := worker.NewSQLStore(database).CompleteJob(t.Context(), claimed.ID, result, claimed.ClaimToken, api.WorkerMergeStatusPending, false, "", checkpointID, "")
	requireWon(t, "complete worker job with changes", completion.Committed, err)
	return settledRound(t, database, claimed)
}

func settledRound(t testing.TB, database db.ReadHandle, claimed *api.WorkerTask) workerrecords.Round {
	t.Helper()
	records := workerrecords.New(database)
	round, found, err := records.RoundByJob(t.Context(), claimed.ID)
	if err != nil || !found {
		t.Fatalf("read the round of %s: found=%t err=%v", claimed.ID, found, err)
	}
	rounds, err := records.Rounds(t.Context(), coordinator(*claimed), round.WorkerID)
	testutil.FailErr(t, "read worker rounds", err)
	for _, settled := range rounds {
		if settled.JobID == claimed.ID {
			return settled
		}
	}
	t.Fatalf("worker %s lists no round for %s", round.WorkerID, claimed.ID)
	return workerrecords.Round{}
}

// Reach moves a claimed job to status by the transition the product uses. A
// job is held for an open decision and parked on a wait, both of which belong
// to the worker's chat.
func Reach(t testing.TB, database db.ReadHandle, queue *worker.SQLQueue, claimed *api.WorkerTask, status api.WorkerStatus) {
	t.Helper()
	var won bool
	var err error
	switch status {
	case api.WorkerStatusRunning:
		return
	case api.WorkerStatusPending:
		won, err = queue.Retry(t.Context(), claimed, errors.New("seeded failure"))
	case api.WorkerStatusWaiting:
		won, err = park(t, database, queue, claimed)
	case api.WorkerStatusHeld:
		child := chatOf(t, database, queue, claimed)
		testutil.FailErr(t, "ask for a decision", sessiondecisions.NewSQL(database).Put(t.Context(), api.WorkerDecisionRequest{
			ChildSessionID: child, WorkerID: claimed.ID, Question: "Proceed?", Options: []string{"continue", "stop"},
		}))
		won, err = queue.Complete(t.Context(), claimed, api.WorkerResult{Status: string(api.WorkerSummaryStatusNeedsDecision)})
	case api.WorkerStatusComplete:
		won, err = queue.Complete(t.Context(), claimed, api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)})
	case api.WorkerStatusFailed:
		won, err = queue.Fail(t.Context(), claimed, errors.New("seeded failure"))
	case api.WorkerStatusCanceled:
		won, err = queue.CancelTransition(t.Context(), claimed.ID, nil)
	default:
		t.Fatalf("no way to reach worker status %q", status)
	}
	requireWon(t, "move worker job to "+string(status), won, err)
}

func park(t testing.TB, database db.ReadHandle, queue *worker.SQLQueue, claimed *api.WorkerTask) (bool, error) {
	t.Helper()
	_, err := (&awaitstore.Store{DB: database}).Arm(t.Context(), awaitstore.Lease{
		SessionID: chatOf(t, database, queue, claimed), RootSessionID: claimed.ParentSessionID, ProjectID: claimed.ProjectID,
		WorkerJobID: claimed.ID, ToolCallID: "wait:" + claimed.ID, ProfileID: "implement",
		Deadline: time.Now().UTC().Add(time.Hour), Conditions: []awaitstore.Condition{parkedOn},
	})
	testutil.FailErr(t, "arm worker wait", err)
	return queue.Park(t.Context(), claimed)
}

// Resume ends the wait a parked job is held by and claims the job again.
func Resume(t testing.TB, database db.ReadHandle, queue *worker.SQLQueue, jobID string) *api.WorkerTask {
	t.Helper()
	task, found := worker.NewSQLServices(database, 1).Tasks.Get(jobID)
	if !found {
		t.Fatalf("worker job %s missing", jobID)
	}
	waits := &awaitstore.Store{DB: database}
	lease, armed, err := waits.ForSession(t.Context(), task.ChildSessionID)
	if err != nil || !armed {
		t.Fatalf("read the wait of %s: armed=%t err=%v", jobID, armed, err)
	}
	won, err := waits.SettleLease(t.Context(), lease.ID, string(db.WaitLeaseStatusResolved), parkedOn)
	requireWon(t, "resolve worker wait", won, err)
	_, err = queue.ResumeReadyWaits(t.Context())
	testutil.FailErr(t, "resume parked worker", err)
	return Claim(t, queue, jobID)
}

func chatOf(t testing.TB, database db.ReadHandle, queue *worker.SQLQueue, claimed *api.WorkerTask) string {
	t.Helper()
	if claimed.ChildSessionID != "" {
		return claimed.ChildSessionID
	}
	return OpenChat(t, database, queue, claimed.ID).ID
}

func requireWon(t testing.TB, step string, won bool, err error) {
	t.Helper()
	testutil.FailErr(t, step, err)
	if !won {
		t.Fatalf("%s: the transition was refused", step)
	}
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
