package workers

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/chats"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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
				testutil.FailErr(f.t, "stop the round", err)
			},
			"after the app closed": func(f *workerFlow, jobID string) {
				_, err := f.h.Workers.Queue.RequestCancellation(f.ctx, jobID, workerrecords.NewStop(workerrecords.StopByPerson, ""))
				testutil.FailErr(f.t, "record the stop", err)
				_, err = f.h.Store.DB().ExecContext(f.ctx, "UPDATE worker_jobs SET lease_expires_at = ? WHERE id = ? AND status = 'running'",
					timelayout.Format(time.Now().UTC().Add(-time.Hour)), jobID)
				testutil.FailErr(f.t, "end the lease of the closed app", err)
				_, err = f.h.Workers.Queue.RecoverExpiredClaims(f.ctx)
				testutil.FailErr(f.t, "recover after the start", err)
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

// Deleting an unrelated chat whose ID was stored as the root of another tree's
// damaged worker chat must refuse and name that chat, both while the worker's
// round is open and once it is settled. Deleting the damaged chat by itself
// closes its worker and then lets the unrelated chat delete cleanly.
func TestDeletingAnotherChatRefusesDamagedWorkerChatFromAnotherTree(t *testing.T) {
	f := newWorkerFlow(t, "cross-tree-damaged-chat")
	f.scripts.Push(orchestration.ProfileRepoResearcher, delivers("complete", "Read the project."))
	f.start("reader", orchestration.ProfileRepoResearcher, "Inspect the project.")
	f.drain()
	chat := f.worker("reader").Worker.ChildSessionID
	f.run("instruct_worker", map[string]any{"worker": "reader", "instructions": "Look again."})
	rounds := f.worker("reader").Rounds
	jobID := rounds[len(rounds)-1].JobID
	otherID := f.damageChat(chat)

	chatService := f.h.Sessions.Manager.Chats
	assertCrossTreeRefusal := func(stage string) {
		t.Helper()
		err := chatService.Delete(f.ctx, otherID)
		var crossTree *db.CrossTreeSessionDeleteError
		if !errors.As(err, &crossTree) || !slices.Contains(crossTree.ForeignIDs, chat) || !strings.Contains(err.Error(), chat) {
			t.Fatalf("delete unrelated chat (%s) err = %v, want CrossTreeSessionDeleteError naming %s", stage, err, chat)
		}
		if _, getErr := f.h.Store.Sessions.Get(f.ctx, otherID); getErr != nil {
			t.Fatalf("unrelated chat missing after refused delete (%s): %v", stage, getErr)
		}
		if _, getErr := f.h.Store.Sessions.Get(f.ctx, chat); getErr != nil {
			t.Fatalf("damaged worker chat missing after refused delete (%s): %v", stage, getErr)
		}
		if w := f.worker("reader").Worker; w.ChildSessionID != chat || w.ClosedReason != "" {
			t.Fatalf("worker changed after refused delete (%s): %+v", stage, w)
		}
	}

	assertCrossTreeRefusal("round open")

	_, err := f.h.Workers.Cancel.CancelJob(f.ctx, jobID, "")
	testutil.FailErr(t, "stop open round", err)
	assertCrossTreeRefusal("round settled")

	testutil.FailErr(t, "delete damaged worker chat by itself", chatService.Delete(f.ctx, chat))
	if w := f.worker("reader").Worker; w.ClosedReason != workerrecords.CloseChatDeleted {
		t.Fatalf("worker after deleting damaged chat = %+v, want closed (%s)", w, workerrecords.CloseChatDeleted)
	}
	testutil.FailErr(t, "delete unrelated chat after damaged chat removed", chatService.Delete(f.ctx, otherID))
}

// A worker whose latest round job has an unreadable scope_json must not start
// a new round under a fabricated read scope.
func TestUnreadableScopeOnLatestJobStartsNoRound(t *testing.T) {
	f := newWorkerFlow(t, "unreadable-latest-scope")
	f.scripts.Push(orchestration.ProfileRepoResearcher, delivers("complete", "First pass."))
	f.start("reader", orchestration.ProfileRepoResearcher, "Inspect the project.")
	f.drain()
	snap := f.worker("reader")
	rounds := snap.Rounds
	if len(rounds) != 1 {
		t.Fatalf("initial rounds = %d, want 1", len(rounds))
	}
	_, err := f.h.Store.DB().ExecContext(f.ctx, `UPDATE worker_jobs SET scope_json = '{"mode":"unknown"}' WHERE id = ?`, rounds[0].JobID)
	testutil.FailErr(t, "corrupt scope_json", err)

	_, instructErr := f.invoke("instruct_worker", map[string]any{"worker": "reader", "instructions": "Second pass."}, tools.TurnWorkerRoster{
		Known:  true,
		Rounds: map[string]int64{"reader": rounds[0].Ordinal},
	})
	if rej := toolrejection.AsToolReject(instructErr); rej == nil || rej.Code != policycode.InstructWorkerRecovering {
		t.Fatalf("instruct_worker with unreadable scope err = %v, want %s", instructErr, policycode.InstructWorkerRecovering)
	}
	var roundCount int
	err = f.h.Store.DB().QueryRowContext(f.ctx, `SELECT COUNT(*) FROM worker_rounds WHERE worker_id = ?`, snap.Worker.ID).Scan(&roundCount)
	testutil.FailErr(t, "count worker rounds", err)
	if roundCount != 1 {
		t.Fatalf("rounds after damaged scope = %d, want 1 (no new round started)", roundCount)
	}
}

// A job whose scope_json cannot be read must still be stoppable from the pane
// and after a restart in both pending and held states, settling its round so
// its chat can be deleted.
func TestDamagedScopeJobCanBeStopped(t *testing.T) {
	for _, status := range []api.WorkerStatus{api.WorkerStatusPending, api.WorkerStatusHeld} {
		for name, stop := range map[string]func(*workerFlow, string){
			"from the pane": func(f *workerFlow, jobID string) {
				res, err := f.h.Workers.Cancel.CancelJob(f.ctx, jobID, "stop damaged job")
				testutil.FailErr(f.t, "cancel damaged job from pane", err)
				if res.Status != api.WorkerStatusCanceled {
					f.t.Fatalf("cancel result status = %q, want %q", res.Status, api.WorkerStatusCanceled)
				}
			},
			"after a restart": func(f *workerFlow, jobID string) {
				_, err := f.h.Workers.Queue.RequestCancellation(f.ctx, jobID, workerrecords.NewStop(workerrecords.StopByPerson, "stop before restart"))
				testutil.FailErr(f.t, "record stop before restart", err)
				recovered, err := f.h.Workers.Queue.RecoverExpiredClaims(f.ctx)
				testutil.FailErr(f.t, "recover damaged cancellation after restart", err)
				found := false
				for _, task := range recovered {
					if task.ID == jobID && task.Status == api.WorkerStatusCanceled {
						found = true
						break
					}
				}
				if !found {
					f.t.Fatalf("recovered cancellations = %+v, want canceled job %s", recovered, jobID)
				}
			},
		} {
			t.Run(string(status)+" "+name, func(t *testing.T) {
				f := newWorkerFlow(t, "damaged-scope-stop")
				f.scripts.Push(orchestration.ProfileRepoResearcher, delivers("complete", "First pass."))
				f.start("reader", orchestration.ProfileRepoResearcher, "Inspect the project.")
				f.drain()
				chat := f.worker("reader").Worker.ChildSessionID
				f.run("instruct_worker", map[string]any{"worker": "reader", "instructions": "Second pass."})
				rounds := f.worker("reader").Rounds
				jobID := rounds[len(rounds)-1].JobID
				f.bringRoundTo(jobID, chat, status)
				f.damageChat(chat)

				_, err := f.h.Store.DB().ExecContext(f.ctx, `UPDATE worker_jobs SET scope_json = '{"mode":"unknown"}' WHERE id = ?`, jobID)
				testutil.FailErr(t, "corrupt scope_json", err)

				chatService := f.h.Sessions.Manager.Chats
				if err := chatService.Delete(f.ctx, chat); !errors.Is(err, chats.ErrSessionBusy) {
					t.Fatalf("delete while damaged job open = %v, want %v", err, chats.ErrSessionBusy)
				}

				stop(f, jobID)

				var gotStatus string
				err = f.h.Store.DB().QueryRowContext(f.ctx, `SELECT status FROM worker_jobs WHERE id = ?`, jobID).Scan(&gotStatus)
				testutil.FailErr(t, "read canceled job status", err)
				if api.WorkerStatus(gotStatus) != api.WorkerStatusCanceled {
					t.Fatalf("job status after stop = %q, want %q", gotStatus, api.WorkerStatusCanceled)
				}
				var settledAt string
				err = f.h.Store.DB().QueryRowContext(f.ctx, `SELECT COALESCE(settled_at, '') FROM worker_rounds WHERE job_id = ?`, jobID).Scan(&settledAt)
				testutil.FailErr(t, "read settled_at", err)
				if settledAt == "" {
					t.Fatalf("worker round for %s still unsettled after stop", jobID)
				}
				testutil.FailErr(t, "delete damaged chat after stop", chatService.Delete(f.ctx, chat))
			})
		}
	}
}

// A deletion refused because of a chat from another tree must not stop or
// disturb the target chat's own waiting worker.
func TestRefusedCrossTreeDeletionLeavesWaitingWorkerUntouched(t *testing.T) {
	f := newWorkerFlow(t, "refused-delete-keeps-waiting-worker")
	f.scripts.Push(orchestration.ProfileRepoResearcher, delivers("complete", "First pass."))
	f.start("reader", orchestration.ProfileRepoResearcher, "Inspect the project.")
	f.drain()
	workerChat := f.worker("reader").Worker.ChildSessionID
	f.run("instruct_worker", map[string]any{"worker": "reader", "instructions": "Wait on second pass."})
	rounds := f.worker("reader").Rounds
	waitingJobID := rounds[len(rounds)-1].JobID
	f.bringRoundTo(waitingJobID, workerChat, api.WorkerStatusWaiting)

	foreignRoot, err := f.h.Store.Sessions.Create(f.ctx, api.CreateSessionRequest{ProjectID: f.sess.ProjectID, Posture: api.SessionPostureBuild}, f.sess.ProjectID)
	testutil.FailErr(t, "create foreign root chat", err)
	foreignChild, err := f.h.Store.Sessions.CreateChild(f.ctx, foreignRoot, api.SpawnChildRequest{AgentType: "researcher"})
	testutil.FailErr(t, "create foreign child chat", err)
	_, err = f.h.Store.DB().ExecContext(f.ctx, "DROP TRIGGER sessions_lineage_immutable")
	testutil.FailErr(t, "allow cross-tree root damage", err)
	_, err = f.h.Store.DB().ExecContext(f.ctx, "UPDATE sessions SET root_session_id = ? WHERE id = ?", f.sess.ID, foreignChild.ID)
	testutil.FailErr(t, "link foreign child root to target chat", err)

	chatService := f.h.Sessions.Manager.Chats
	delErr := chatService.Delete(f.ctx, f.sess.ID)
	var crossTree *db.CrossTreeSessionDeleteError
	if !errors.As(delErr, &crossTree) || !slices.Contains(crossTree.ForeignIDs, foreignChild.ID) {
		t.Fatalf("delete target chat err = %v, want CrossTreeSessionDeleteError naming %s", delErr, foreignChild.ID)
	}
	job, ok := f.h.Workers.Tasks.Get(waitingJobID)
	if !ok || job.Status != api.WorkerStatusWaiting {
		t.Fatalf("waiting worker after refused delete = %+v (ok=%v), want status %q", job, ok, api.WorkerStatusWaiting)
	}
	if w := f.worker("reader").Worker; w.ClosedReason != "" {
		t.Fatalf("waiting worker closed after refused delete: %+v", w)
	}
}

// damageChat gives the chat a root that is not its parent's, so its mode cannot be read.
func (f *workerFlow) damageChat(chat string) string {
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
	return other.ID
}

// bringRoundTo moves the pending job to status. A running one has an unanswered command in its chat.
func (f *workerFlow) bringRoundTo(jobID, chat string, status api.WorkerStatus) {
	f.t.Helper()
	queue := f.h.Workers.Queue
	switch status {
	case api.WorkerStatusPending:
	case api.WorkerStatusHeld:
		_, err := f.h.Store.DB().ExecContext(f.ctx, "UPDATE worker_jobs SET status = 'held', hold_reason = 'pause' WHERE id = ? AND status = 'pending'", jobID)
		testutil.FailErr(f.t, "hold the job", err)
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
	case api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled:
		f.t.Fatalf("bringRoundTo expects an open status, got %q", status)
	default:
		f.t.Fatalf("unexpected worker status %q", status)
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
