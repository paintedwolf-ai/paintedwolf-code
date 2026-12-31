package coordinatorcontrol

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	setupanchor "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watchkind"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerRoundNoticeAndMessageNeedsReplyWakeWaitingCoordinator(t *testing.T) {
	setupanchor.Install()
	informs := map[string]anchor.ID{}
	jobs := map[string]string{"parent-notice": "job-1", "parent-reply": "job-2", "parent-blocked": "job-c"}
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps {
			return loopwake.LoopDeps{
				GetSession: func(_ context.Context, sessionID string) (*api.Session, error) {
					return &api.Session{ID: sessionID, Status: api.SessionStatusIdle}, nil
				},
				IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
				Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
					return settings.DefaultSessionLimits(), nil
				},
				WorkerName: func(context.Context, string) (string, error) { return "fixer", nil },
				ParentWorkerReading: func(_ context.Context, sess *api.Session) (workeroutcomes.ParentReading, error) {
					job := jobs[sess.ID]
					if job == "" {
						return workeroutcomes.ParentReading{Known: true}, nil
					}
					w := workeroutcomes.WorkerReading{
						Key:   workeroutcomes.WorkerRoundKey{WorkerName: "fixer", Ordinal: 1, JobID: job},
						State: workerstate.Working, JobStatus: api.WorkerStatusRunning,
					}
					if job == "job-c" {
						w.State, w.JobStatus = workerstate.Waiting, api.WorkerStatusPending
						w.Prerequisite.ActionableFailure = true
					}
					return workeroutcomes.ParentReading{Known: true, Workers: []workeroutcomes.WorkerReading{w}}, nil
				},
				QueueInform: func(_ context.Context, sessionID string, inform anchor.ID, _ anchor.Envelope) {
					informs[sessionID] = inform
				},
			}
		},
	})
	var watchRunning []string
	workers := &Workers{
		Runtime: rt,
		RoundProvenance: func(context.Context, string) (string, int64, string, int64, bool, error) {
			return "fixer", 1, "", 3, true, nil
		},
		OnWatchRunning: func(_ context.Context, parentID, jobID string, kind watchkind.WorkerEvent, _, _, _ string) {
			watchRunning = append(watchRunning, parentID+":"+jobID+":"+string(kind))
		},
	}
	loop := rt.CoordinatorLoop()
	deadline := time.Now().UTC().Add(10 * time.Minute)
	triggers := []loopwake.WaitTrigger{loopwake.WaitTriggerTimer, loopwake.WaitTriggerAllWorkersIdle}

	var nilWorkers *Workers
	testutil.FailErr(t, "raise notice", nilWorkers.RoundNotice(t.Context(), "parent-nil", kick.WorkerRoundNoticeFacts{JobID: "job-1"}))
	nilWorkers.MessageNeedsReply(t.Context(), "parent-nil", "job-1")
	testutil.FailErr(t, "raise notice", nilWorkers.PrerequisiteBlocked(t.Context(), "parent-nil", "job-c", "job-p", "job-p", "failed"))

	loop.Waits.EnterSleep(t.Context(), "parent-empty-job", deadline, "waiting", triggers, nil, loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
	testutil.FailErr(t, "raise notice", workers.RoundNotice(t.Context(), "", kick.WorkerRoundNoticeFacts{JobID: "job-1"}))
	testutil.FailErr(t, "raise notice", workers.RoundNotice(t.Context(), "parent-empty-job", kick.WorkerRoundNoticeFacts{}))
	workers.MessageNeedsReply(t.Context(), "", "job-1")
	workers.MessageNeedsReply(t.Context(), "parent-empty-job", "   ")
	testutil.FailErr(t, "raise notice", workers.PrerequisiteBlocked(t.Context(), "", "job-c", "job-p", "job-p", "failed"))
	testutil.FailErr(t, "raise notice", workers.PrerequisiteBlocked(t.Context(), "parent-empty-job", "   ", "job-p", "job-p", "failed"))
	if !loop.Waits.IsSleeping("parent-empty-job") {
		t.Fatal("empty job id woke a sleeping coordinator")
	}

	loop.Waits.EnterSleep(t.Context(), "parent-notice", deadline, "waiting", triggers, nil, loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
	testutil.FailErr(t, "raise notice", workers.RoundNotice(t.Context(), "parent-notice", kick.WorkerRoundNoticeFacts{
		JobID:      "job-1",
		AgentType:  "implementer",
		Kind:       kick.RoundNoticeConsumption,
		ModelCalls: 25,
	}))
	if loop.Waits.IsSleeping("parent-notice") || informs["parent-notice"] != anchor.WorkerRoundNotice {
		t.Fatalf("round notice did not wake coordinator: sleeping=%v inform=%q", loop.Waits.IsSleeping("parent-notice"), informs["parent-notice"])
	}

	loop.Waits.EnterSleep(t.Context(), "parent-reply", deadline, "waiting", triggers, nil, loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
	workers.MessageNeedsReply(t.Context(), "parent-reply", "job-2")
	if loop.Waits.IsSleeping("parent-reply") {
		t.Fatal("message needs reply did not wake coordinator")
	}

	loop.Waits.EnterSleep(t.Context(), "parent-blocked", deadline, "waiting", triggers, nil, loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
	testutil.FailErr(t, "raise notice", workers.PrerequisiteBlocked(t.Context(), "parent-blocked", "job-c", "job-p", "job-p", "failed"))
	if loop.Waits.IsSleeping("parent-blocked") {
		t.Fatal("prerequisite blocked did not wake coordinator")
	}
	if len(watchRunning) != 3 {
		t.Fatalf("OnWatchRunning calls = %v, want 3", watchRunning)
	}
}
