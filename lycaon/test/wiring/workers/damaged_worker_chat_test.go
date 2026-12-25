package workers

import (
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/chats"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// A damaged worker chat waits for its open round before it can be deleted, so a stop must end that
// round in every state it can be in, although the chat's mode can no longer be read.
func TestAStopEndsTheRoundOfADamagedWorkerChat(t *testing.T) {
	for _, status := range []api.WorkerStatus{api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusHeld} {
		for name, stop := range map[string]func(*workerFlow, string){
			"by a person": func(f *workerFlow, jobID string) {
				_, err := f.h.Workers.Cancel.CancelJob(f.ctx, jobID, "")
				testutil.FailErr(t, "stop the round", err)
			},
			"after the app closed": func(f *workerFlow, jobID string) {
				_, err := f.h.Workers.Queue.RequestCancellation(f.ctx, jobID, workerrecords.NewStop(workerrecords.StopByPerson, ""))
				testutil.FailErr(t, "record the stop", err)
				_, err = f.h.Store.DB().ExecContext(f.ctx, "UPDATE worker_jobs SET lease_expires_at = ? WHERE id = ? AND status = 'running'",
					timelayout.Format(time.Now().UTC().Add(-time.Hour)), jobID)
				testutil.FailErr(t, "end the lease of the closed app", err)
				_, err = f.h.Workers.Queue.RecoverExpiredClaims(f.ctx)
				testutil.FailErr(t, "recover after the start", err)
			},
		} {
			t.Run(string(status)+" "+name, func(t *testing.T) {
				f := newWorkerFlow(t, "damaged-worker-chat")
				f.scripts.Push(orchestration.ProfileRepoResearcher, delivers("complete", "Read the project."))
				f.start("reader", orchestration.ProfileRepoResearcher, "Inspect the project.")
				f.drain()
				chat := f.worker("reader").Worker.ChildSessionID
				f.run("instruct_worker", map[string]any{"worker": "reader", "instructions": "Look again."})
				rounds := f.worker("reader").Rounds
				jobID := rounds[len(rounds)-1].JobID
				f.damageChat(chat)
				f.bringRoundTo(jobID, chat, status)

				chatService := f.h.Sessions.Manager.Chats
				if err := chatService.Delete(f.ctx, chat); !errors.Is(err, chats.ErrSessionBusy) {
					t.Fatalf("deletion under the open round = %v, want %v", err, chats.ErrSessionBusy)
				}
				stop(f, jobID)
				if job, ok := f.h.Workers.Tasks.Get(jobID); !ok || job.Status != api.WorkerStatusCanceled {
					t.Fatalf("job after the stop = %+v, want it canceled", job)
				}
				testutil.FailErr(t, "delete the damaged chat", chatService.Delete(f.ctx, chat))
				if w := f.worker("reader").Worker; w.ClosedReason != workerrecords.CloseChatDeleted {
					t.Fatalf("worker of the deleted chat = %+v, want it closed for the deletion", w)
				}
			})
		}
	}
}

// damageChat gives the chat a root that is not its parent's, so its mode cannot be read.
func (f *workerFlow) damageChat(chat string) {
	f.t.Helper()
	other, err := f.h.Store.Sessions.Create(f.ctx, api.CreateSessionRequest{ProjectID: f.sess.ProjectID, Posture: api.SessionPostureBuild}, f.sess.ProjectID)
	testutil.FailErr(f.t, "create an unrelated chat", err)
	_, err = f.h.Store.DB().ExecContext(f.ctx, "DROP TRIGGER sessions_lineage_immutable")
	testutil.FailErr(f.t, "allow the damage", err)
	_, err = f.h.Store.DB().ExecContext(f.ctx, "UPDATE sessions SET root_session_id = ? WHERE id = ?", other.ID, chat)
	testutil.FailErr(f.t, "damage the chat", err)
	if _, err := f.h.Store.ResolveEffectiveMode(f.ctx, chat); err == nil {
		f.t.Fatal("the damaged chat still has a mode")
	}
}

// bringRoundTo moves the pending job to status. A running one has an unanswered command in its chat.
func (f *workerFlow) bringRoundTo(jobID, chat string, status api.WorkerStatus) {
	f.t.Helper()
	queue := f.h.Workers.Queue
	switch status {
	case api.WorkerStatusHeld:
		testutil.FailErr(f.t, "hold the job", queue.Hold(f.ctx, jobID))
	case api.WorkerStatusRunning, api.WorkerStatusWaiting:
		task, err := queue.ClaimNext(f.ctx, worker.ClaimRequest{ProjectID: f.sess.ProjectID, ExecutionTarget: api.ExecutionTargetLocal, ClaimedBy: "damaged-chat-test"})
		testutil.FailErr(f.t, "claim the job", err)
		if task == nil || task.ID != jobID {
			f.t.Fatalf("claimed %+v, want job %s", task, jobID)
		}
		if status == api.WorkerStatusRunning {
			f.leaveCommandUnanswered(chat)
			testutil.FailErr(f.t, "mark the chat busy", f.h.Store.Sessions.SetSessionStatus(f.ctx, chat, api.SessionStatusBusy))
			break
		}
		if parked, err := queue.Park(f.ctx, task); err != nil || !parked {
			f.t.Fatalf("park the job: %t %v", parked, err)
		}
	}
	if job, ok := f.h.Workers.Tasks.Get(jobID); !ok || job.Status != status {
		f.t.Fatalf("job = %+v, want it %s", job, status)
	}
}

func (f *workerFlow) leaveCommandUnanswered(chat string) {
	f.t.Helper()
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		f.t.Fatal("command contract is not declared")
	}
	testutil.FailErr(f.t, "append the call", f.h.Store.Transcript.AppendMessages(f.ctx, chat, api.Message{
		ID: "open-call", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "call", Name: "command"}},
	}))
	_, err := invocation.NewSQLRecorder(f.h.Store.DB()).Begin(f.ctx, invocation.Start{
		ProjectID: f.sess.ProjectID, SessionID: chat, AssistantMessageID: "open-call", ToolCallID: "call", ToolName: "command",
		Args: map[string]any{}, Contract: contract,
	})
	testutil.FailErr(f.t, "begin the call", err)
}
