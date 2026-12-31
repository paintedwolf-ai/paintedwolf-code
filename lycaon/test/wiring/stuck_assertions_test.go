package wiring

import (
	"testing"

	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestInspectSessionForwardProgressDistinguishesProducersFromStrandedStates(t *testing.T) {
	t.Run("asking worker without kick or nudge is stranded", func(t *testing.T) {
		h := BuildForTest(t, WithoutCoordinatorLoop())
		ctx := h.OwnerCtx(t, t.Context())
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, "stranded-asking"))
		testutil.FailErr(t, "create session", err)

		id, err := h.Workers.Queue.EnqueueWithProjectID(ctx, sess.ProjectID, api.WorkerTask{
			ParentSessionID: sess.ID,
			ProjectID:       sess.ProjectID,
			WorkerName:      "ask-worker",
			AgentType:       "path-explorer",
			Prompt:          "Check auth.",
			Brief:           "Check auth",
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "enqueue worker", err)
		claimed, err := h.Workers.Queue.ClaimNext(ctx, worker.ClaimRequest{
			ProjectID:       sess.ProjectID,
			ClaimedBy:       "test-fixture",
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "claim worker", err)
		child, err := h.Store.Sessions.CreateChild(ctx, sess, api.SpawnChildRequest{
			AgentType: "path-explorer",
			Prompt:    "Check auth.",
		})
		testutil.FailErr(t, "create child", err)
		testutil.FailErr(t, "bind child", h.Workers.Queue.SetChildSessionID(ctx, id, child.ID))
		testdbseed.InsertWorkerRound(t, h.DB, id)
		_, err = sessiondecisions.NewSQL(h.DB).Put(ctx, api.WorkerDecisionRequest{
			ChildSessionID: child.ID,
			WorkerID:       id,
			Question:       "Choose",
			Options:        []string{"A", "B"},
		})
		testutil.FailErr(t, "record decision", err)
		won, err := h.Workers.Queue.Complete(ctx, claimed, api.WorkerResult{Status: "needs_decision", Summary: "choose"})
		testutil.FailErr(t, "suspend worker asking", err)
		if !won {
			t.Fatal("expected decision suspension claim to win")
		}

		reader := h.Boards.WorkerReader()
		reading, err := workeroutcomes.ReadParent(ctx, workeroutcomes.ReadParentRequest{
			ProjectID:            sess.ProjectID,
			CoordinatorSessionID: sess.ID,
			WorkerEnabled:        true,
			Ledger:               h.Workers.Tasks,
			Facts: workeroutcomes.WorkerFactsPort{
				Records:      reader.Records,
				Decisions:    reader.Decisions,
				Readiness:    workeroutcomes.WorkerReadiness(reader.Readiness),
				ApprovalWait: reader.ApprovalWait,
			},
		})
		testutil.FailErr(t, "ReadParent asking", err)
		if reading.Work().AskingCount != 1 {
			t.Fatalf("fixture AskingCount = %d, want 1", reading.Work().AskingCount)
		}

		st, err := inspectSessionForwardProgress(ctx, h, sess.ID)
		testutil.FailErr(t, "inspectSessionForwardProgress", err)
		if st.inFlightWorkers != 0 || st.hasForwardProgress() {
			t.Fatalf("stranded asking worker reported forward progress: %+v", st)
		}
	})

	t.Run("bare parked worker without wait lease is stranded", func(t *testing.T) {
		h := BuildForTest(t, WithoutCoordinatorLoop())
		ctx := h.OwnerCtx(t, t.Context())
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, "stranded-parked"))
		testutil.FailErr(t, "create session", err)

		_, err = h.Workers.Queue.EnqueueWithProjectID(ctx, sess.ProjectID, api.WorkerTask{
			ParentSessionID: sess.ID,
			ProjectID:       sess.ProjectID,
			WorkerName:      "parked-worker",
			AgentType:       "path-explorer",
			Prompt:          "Watch read.",
			Brief:           "Watch read",
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "enqueue worker", err)
		claimed, err := h.Workers.Queue.ClaimNext(ctx, worker.ClaimRequest{
			ProjectID:       sess.ProjectID,
			ClaimedBy:       "test-fixture",
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "claim worker", err)
		won, err := h.Workers.Queue.Park(ctx, claimed)
		testutil.FailErr(t, "park worker", err)
		if !won {
			t.Fatal("expected park claim to win")
		}

		st, err := inspectSessionForwardProgress(ctx, h, sess.ID)
		testutil.FailErr(t, "inspectSessionForwardProgress", err)
		if st.inFlightWorkers != 0 || st.hasForwardProgress() {
			t.Fatalf("bare parked worker without lease reported forward progress: %+v", st)
		}
	})

	t.Run("running worker is a live producer", func(t *testing.T) {
		h := BuildForTest(t, WithoutCoordinatorLoop())
		ctx := h.OwnerCtx(t, t.Context())
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, "live-running"))
		testutil.FailErr(t, "create session", err)

		_, err = h.Workers.Queue.EnqueueWithProjectID(ctx, sess.ProjectID, api.WorkerTask{
			ParentSessionID: sess.ID,
			ProjectID:       sess.ProjectID,
			WorkerName:      "running-worker",
			AgentType:       "path-explorer",
			Prompt:          "Inspect code.",
			Brief:           "Inspect code",
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "enqueue worker", err)
		_, err = h.Workers.Queue.ClaimNext(ctx, worker.ClaimRequest{
			ProjectID:       sess.ProjectID,
			ClaimedBy:       "test-fixture",
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "claim worker", err)

		st, err := inspectSessionForwardProgress(ctx, h, sess.ID)
		testutil.FailErr(t, "inspectSessionForwardProgress", err)
		if st.inFlightWorkers != 1 || !st.hasForwardProgress() {
			t.Fatalf("running producer did not report forward progress: %+v", st)
		}
	})

	t.Run("nil worker queue does not dereference typed-nil ledger", func(t *testing.T) {
		h := BuildForTest(t, WithoutCoordinatorLoop())
		ctx := h.OwnerCtx(t, t.Context())
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, "nil-queue"))
		testutil.FailErr(t, "create session", err)
		origQueue := h.Workers.Queue
		h.Workers.Queue = nil
		t.Cleanup(func() { h.Workers.Queue = origQueue })

		st, err := inspectSessionForwardProgress(ctx, h, sess.ID)
		testutil.FailErr(t, "inspectSessionForwardProgress nil queue", err)
		if st.inFlightWorkers != 0 {
			t.Fatalf("nil queue reported inFlightWorkers=%d, want 0", st.inFlightWorkers)
		}
	})
}
