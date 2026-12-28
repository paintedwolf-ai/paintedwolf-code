package wiring

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func phaseDeliveryPromptManifest() workflowdef.Manifest {
	return workflowdef.Manifest{
		ID:       "phase-delivery-boot",
		Version:  "1.0.0",
		Name:     "Phase Delivery Boot",
		Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "go"},
		Phases:   []string{"work", "done"},
		Controls: workflowdef.ManifestControls{},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "work",
				ActivityLabel: "Work",
				OnEnter:       workflowdef.PhaseOnEnter{PromptCoordinator: true},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
}

func TestBootRecoversOwedPhaseDeliveryAndSecondBootIsQuiet(t *testing.T) {
	dir := t.TempDir()
	var sessionID, runID string
	var entryID int64

	// Boot 0: commit run start while loop is disabled so the owed prompt never runs.
	t.Run("boot_0_commit_without_delivery", func(t *testing.T) {
		h := BuildForTestAt(t, dir, WithRecordingLLM())
		limits := &enabledLoopLimits{}
		limits.enabled.Store(false)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, t.Context())
		projectDir := h.ProjectDir(t, "boot-delivery")
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, projectDir)
		testutil.FailErr(t, "create session", err)
		sessionID = sess.ID

		h.RegisterManifest(phaseDeliveryPromptManifest())
		run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "phase-delivery-boot", WorkflowVersion: "1.0.0", Request: "go", OperationID: "op-boot-delivery-1",
		})
		testutil.FailErr(t, "StartHuman", err)
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		runID = run.ID

		vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, runID)
		testutil.FailErr(t, "read vars after boot 0", err)
		wake, ok := runstate.CommittedPhaseWakeFromVars(vars, run)
		if !ok || !wake.WakeOwed || wake.EntryID <= 0 {
			t.Fatalf("boot 0 phase wake = (%+v, %v), want WakeOwed=true", wake, ok)
		}
		entryID = wake.EntryID
	})

	// Boot 1: fresh host reopens DB with empty in-memory queue, recovers and delivers once.
	t.Run("boot_1_recovers_and_clears_owed", func(t *testing.T) {
		h := BuildForTestAt(t, dir, WithRecordingLLM())
		limits := &enabledLoopLimits{}
		limits.enabled.Store(true)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, t.Context())
		h.RegisterManifest(phaseDeliveryPromptManifest())

		before := countCoordinatorRequests(h.LLM.Requests())
		testutil.FailErr(t, "RecoverOpenRuns boot 1", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

		got := countCoordinatorRequests(h.LLM.Requests()) - before
		if got != 1 {
			t.Fatalf("boot 1 coordinator requests = %d, want 1", got)
		}
		run, err := h.Workflows.Manager.Store.Runs.Get(ctx, runID)
		testutil.FailErr(t, "reload run after boot 1", err)
		vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, runID)
		testutil.FailErr(t, "reload vars after boot 1", err)
		wake, ok := runstate.CommittedPhaseWakeFromVars(vars, run)
		if !ok || wake.WakeOwed || wake.EntryID != entryID {
			t.Fatalf("after boot 1 wake = (%+v, %v), want WakeOwed=false EntryID=%d", wake, ok, entryID)
		}
	})

	// Boot 2: fresh host sees WakeOwed=false and emits zero wakes.
	t.Run("boot_2_quiet_for_already_delivered_entry", func(t *testing.T) {
		h := BuildForTestAt(t, dir, WithRecordingLLM())
		limits := &enabledLoopLimits{}
		limits.enabled.Store(true)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, t.Context())
		h.RegisterManifest(phaseDeliveryPromptManifest())

		before := countCoordinatorRequests(h.LLM.Requests())
		testutil.FailErr(t, "RecoverOpenRuns boot 2", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

		got := countCoordinatorRequests(h.LLM.Requests()) - before
		if got != 0 {
			t.Fatalf("boot 2 coordinator requests = %d, want 0 (session %s)", got, sessionID)
		}

		// Replaying the same start operation or calling ReconcileRun unchanged
		// after cold boot must also honor the stored consumed receipt (0 wakes).
		_, err := h.Workflows.Manager.Starts.StartHuman(ctx, sessionID, api.StartWorkflowRunRequest{
			WorkflowID: "phase-delivery-boot", WorkflowVersion: "1.0.0", Request: "go", OperationID: "op-boot-delivery-1",
		})
		testutil.FailErr(t, "replay StartHuman after cold boot", err)
		_, err = h.Workflows.Manager.Children.ReconcileRun(ctx, runID)
		testutil.FailErr(t, "unchanged ReconcileRun after cold boot", err)
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		if after := countCoordinatorRequests(h.LLM.Requests()) - before; after != 0 {
			t.Fatalf("boot 2 replay/reconcile coordinator requests = %d, want 0", after)
		}
	})
}

func TestBootDeliversAfterHostInterruptionAndFailsClosedOnAckFailure(t *testing.T) {
	t.Run("boot_delivers_when_host_interruption_authorized_handoff", func(t *testing.T) {
		dir := t.TempDir()
		t.Run("seed", func(t *testing.T) {
			h := BuildForTestAt(t, dir, WithRecordingLLM())
			limits := &enabledLoopLimits{}
			limits.enabled.Store(false)
			h.Sessions.Manager.Limits.SetProvider(limits)
			ctx := h.OwnerCtx(t, t.Context())
			sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, "boot-host-int"))
			testutil.FailErr(t, "create session", err)
			h.RegisterManifest(phaseDeliveryPromptManifest())
			_, err = h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
				WorkflowID: "phase-delivery-boot", WorkflowVersion: "1.0.0", Request: "go",
			})
			testutil.FailErr(t, "StartHuman", err)
			h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

			exec, err := h.Store.Turns.BeginTurn(ctx, store.TurnStart{
				SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
			})
			testutil.FailErr(t, "begin turn", err)
			testutil.FailErr(t, "settle host-interrupted turn", h.Store.Turns.SettleTurnWithHandoff(
				ctx, exec.Turn.ID, exec.Attempt.ID, store.TurnStatusInterrupted, true, "", "{}", "host continuation",
			))
		})

		h := BuildForTestAt(t, dir, WithRecordingLLM())
		limits := &enabledLoopLimits{}
		limits.enabled.Store(true)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, t.Context())
		h.RegisterManifest(phaseDeliveryPromptManifest())

		before := countCoordinatorRequests(h.LLM.Requests())
		testutil.FailErr(t, "RecoverOpenRuns after host interruption", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		if got := countCoordinatorRequests(h.LLM.Requests()) - before; got != 1 {
			t.Fatalf("boot after host interruption delivered %d coordinator requests, want 1", got)
		}
	})

	t.Run("failed_acknowledge_fails_turn_and_blocks_duplicate_across_restart", func(t *testing.T) {
		dir := t.TempDir()
		var sessionID string
		t.Run("boot_1_ack_fails", func(t *testing.T) {
			h := BuildForTestAt(t, dir, WithRecordingLLM())
			limits := &enabledLoopLimits{}
			limits.enabled.Store(true)
			h.Sessions.Manager.Limits.SetProvider(limits)
			ctx := h.OwnerCtx(t, t.Context())
			sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, "boot-ack-fail"))
			testutil.FailErr(t, "create session", err)
			sessionID = sess.ID
			h.RegisterManifest(phaseDeliveryPromptManifest())

			h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Observations.AcknowledgePhaseEntry = func(context.Context, string, int64, string) error {
				return errors.New("injected ack write failure")
			}
			_, err = h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
				WorkflowID: "phase-delivery-boot", WorkflowVersion: "1.0.0", Request: "go",
			})
			testutil.FailErr(t, "StartHuman", err)
			h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

			head, err := h.Store.Turns.LatestTurnHeadState(ctx, sessionID)
			testutil.FailErr(t, "read turn head after ack failure", err)
			if head.Status != store.TurnStatusFailed || head.ContinuationHandoff {
				t.Fatalf("turn head after ack failure = %+v, want failed without handoff", head)
			}
		})

		// Restart: failed turn head prevents duplicate automatic delivery.
		h := BuildForTestAt(t, dir, WithRecordingLLM())
		limits := &enabledLoopLimits{}
		limits.enabled.Store(true)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, t.Context())
		h.RegisterManifest(phaseDeliveryPromptManifest())

		before := countCoordinatorRequests(h.LLM.Requests())
		testutil.FailErr(t, "RecoverOpenRuns after ack failure", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		if got := countCoordinatorRequests(h.LLM.Requests()) - before; got != 0 {
			t.Fatalf("boot after ack failure delivered %d duplicate requests, want 0", got)
		}
	})
}

func TestBootRespectsPersonStopAndPriorFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status store.TurnStatus
	}{
		{name: "person_stop", status: store.TurnStatusInterrupted},
		{name: "prior_failure", status: store.TurnStatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Run("seed", func(t *testing.T) {
				h := BuildForTestAt(t, dir, WithRecordingLLM())
				limits := &enabledLoopLimits{}
				limits.enabled.Store(false)
				h.Sessions.Manager.Limits.SetProvider(limits)
				ctx := h.OwnerCtx(t, t.Context())
				projectDir := h.ProjectDir(t, "boot-blocked-"+tc.name)
				sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, projectDir)
				testutil.FailErr(t, "create session", err)
				h.RegisterManifest(phaseDeliveryPromptManifest())
				_, err = h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
					WorkflowID: "phase-delivery-boot", WorkflowVersion: "1.0.0", Request: "go",
				})
				testutil.FailErr(t, "StartHuman", err)
				h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

				// Record a terminal stopped or failed turn without continuation handoff.
				exec, err := h.Store.Turns.BeginTurn(ctx, store.TurnStart{
					SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
				})
				testutil.FailErr(t, "begin turn", err)
				testutil.FailErr(t, "settle turn", h.Store.Turns.SettleTurnWithHandoff(
					ctx, exec.Turn.ID, exec.Attempt.ID, tc.status, false, "", "{}", "stopped",
				))
			})

			h := BuildForTestAt(t, dir, WithRecordingLLM())
			limits := &enabledLoopLimits{}
			limits.enabled.Store(true)
			h.Sessions.Manager.Limits.SetProvider(limits)
			ctx := h.OwnerCtx(t, t.Context())
			h.RegisterManifest(phaseDeliveryPromptManifest())

			before := countCoordinatorRequests(h.LLM.Requests())
			testutil.FailErr(t, "RecoverOpenRuns", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
			h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
			if got := countCoordinatorRequests(h.LLM.Requests()) - before; got != 0 {
				t.Fatalf("boot after %s delivered %d coordinator requests, want 0", tc.name, got)
			}
		})
	}
}

func TestAnsweringUnderHostHoldPreservesWakeOwedAndReplayDoesNotCancelAnswer(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(false)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, t.Context())
	projectDir := h.ProjectDir(t, "host-hold-targeting")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, projectDir)
	testutil.FailErr(t, "create session", err)

	// Register a pending host obligation so the initial phase parks on start.
	pendingOb := &stubObligationKind{
		kind:   "scan",
		status: api.WorkflowRunObligation{Kind: "scan", Status: api.ObligationStatusPending},
	}
	h.Workflows.Manager.Obligations.Register(pendingOb)
	h.RegisterManifest(workflowdef.Manifest{
		ID:       "host-hold-start",
		Version:  "1.0.0",
		Name:     "Host Hold Start",
		Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "go"},
		Phases:   []string{"ingest", "done"},
		Controls: workflowdef.ManifestControls{},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "ingest",
				ActivityLabel: "Ingest",
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{workflowdef.ObligationGateLeaf("scan")},
				OnEnter: workflowdef.PhaseOnEnter{
					PromptCoordinator: true,
					Obligations:       []workflowdef.ObligationDef{{Kind: "scan", Params: map[string]any{"categories": []any{"security"}}}},
				},
				Next: "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})

	// Attach a preceding turn before StartHuman: start must cancel ONLY this turn.
	t1Ctx, t1Release := h.Sessions.Manager.Runner.Execution.Attach(ctx, sess.ID)
	defer t1Release()

	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "host-hold-start", WorkflowVersion: "1.0.0", Request: "go",
	})
	testutil.FailErr(t, "StartHuman", err)
	if !errors.Is(context.Cause(t1Ctx), execution.ErrHostContinuation) {
		t.Fatalf("preceding turn cause = %v, want ErrHostContinuation", context.Cause(t1Ctx))
	}
	t1Release()

	// Attach a new turn (human answer under host hold) and reconcile: must NOT be canceled.
	t2Ctx, t2Release := h.Sessions.Manager.Runner.Execution.Attach(ctx, sess.ID)
	defer t2Release()
	_, err = h.Workflows.Manager.Children.ReconcileRun(ctx, run.ID)
	testutil.FailErr(t, "ReconcileRun during host hold", err)
	if t2Ctx.Err() != nil {
		t.Fatalf("newer turn during host hold was canceled: %v (cause=%v)", t2Ctx.Err(), context.Cause(t2Ctx))
	}

	// AnsweringUnderHost observation must NOT clear WakeOwed.
	obs := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Observations
	obs.ObservePrompt(ctx, sess.ID)(inject.CoordinatorTurnFrame{
		WorkflowRevision:   run.Revision,
		WorkflowEntryID:    1,
		AnsweringUnderHost: true,
		RunContext:         api.CoordinatorRunContext{RunID: run.ID, CurrentPhase: "ingest"},
	})
	vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "read vars after AnsweringUnderHost", err)
	if wake, ok := runstate.CommittedPhaseWakeFromVars(vars, run); !ok || !wake.WakeOwed {
		t.Fatalf("WakeOwed cleared by AnsweringUnderHost: (%+v, %v)", wake, ok)
	}

	// Matching normal observation clears WakeOwed.
	obs.ObservePrompt(ctx, sess.ID)(inject.CoordinatorTurnFrame{
		WorkflowRevision:   run.Revision,
		WorkflowEntryID:    1,
		AnsweringUnderHost: false,
		RunContext:         api.CoordinatorRunContext{RunID: run.ID, CurrentPhase: "ingest"},
	})
	vars, err = h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "read vars after matching observation", err)
	if wake, ok := runstate.CommittedPhaseWakeFromVars(vars, run); !ok || wake.WakeOwed {
		t.Fatalf("WakeOwed not cleared by matching observation: (%+v, %v)", wake, ok)
	}
}

func TestPostChildSamePhaseReturnOwesFreshDelivery(t *testing.T) {
	dir := t.TempDir()
	var parentID string

	childManifest := workflowdef.Manifest{
		ID:       "child-quick",
		Version:  "1.0.0",
		Name:     "Child Quick",
		Phases:   []string{"finish"},
		Controls: workflowdef.ManifestControls{},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "finish", ActivityLabel: "Finish", Terminal: true},
		},
	}
	parentManifest := workflowdef.Manifest{
		ID:       "parent-same-phase",
		Version:  "1.0.0",
		Name:     "Parent Same Phase",
		Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "go"},
		Phases:   []string{"wrap", "done"},
		Controls: workflowdef.ManifestControls{},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:             "wrap",
				ActivityLabel:  "Wrap",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{WorkflowID: "child-quick", Version: "1.0.0"},
				CompleteWhen:   "gates_satisfied",
				Gates:          []string{"fanout_planned"},
				Next:           "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}

	t.Run("boot_0_parent_returns_after_child_without_delivery", func(t *testing.T) {
		h := BuildForTestAt(t, dir, WithRecordingLLM())
		limits := &enabledLoopLimits{}
		limits.enabled.Store(false)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, t.Context())
		projectDir := h.ProjectDir(t, "post-child-return")
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, projectDir)
		testutil.FailErr(t, "create session", err)
		h.RegisterManifest(childManifest)
		h.RegisterManifest(parentManifest)

		run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "parent-same-phase", WorkflowVersion: "1.0.0", Request: "go",
		})
		testutil.FailErr(t, "StartHuman parent", err)
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		parentID = run.ID

		reloaded, err := h.Workflows.Manager.Store.Runs.Get(ctx, parentID)
		testutil.FailErr(t, "reload parent", err)
		if reloaded.Status != api.WorkflowRunStatusRunning || reloaded.CurrentPhase != "wrap" {
			t.Fatalf("parent after child = (%s, %s), want (running, wrap)", reloaded.Status, reloaded.CurrentPhase)
		}
		vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, parentID)
		testutil.FailErr(t, "reload parent vars", err)
		wake, ok := runstate.CommittedPhaseWakeFromVars(vars, reloaded)
		if !ok || !wake.WakeOwed || wake.EntryID <= 1 {
			t.Fatalf("post-child parent wake = (%+v, %v), want fresh EntryID>1 with WakeOwed=true", wake, ok)
		}
	})

	// Boot 1 delivers parent's post-child return once and clears WakeOwed.
	t.Run("boot_1_delivers_parent_return_once", func(t *testing.T) {
		h := BuildForTestAt(t, dir, WithRecordingLLM())
		limits := &enabledLoopLimits{}
		limits.enabled.Store(true)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, t.Context())
		h.RegisterManifest(childManifest)
		h.RegisterManifest(parentManifest)

		before := countCoordinatorRequests(h.LLM.Requests())
		testutil.FailErr(t, "RecoverOpenRuns boot 1", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		if got := countCoordinatorRequests(h.LLM.Requests()) - before; got != 1 {
			t.Fatalf("boot 1 post-child coordinator requests = %d, want 1", got)
		}
	})

	// Boot 2 is quiet.
	t.Run("boot_2_quiet", func(t *testing.T) {
		h := BuildForTestAt(t, dir, WithRecordingLLM())
		limits := &enabledLoopLimits{}
		limits.enabled.Store(true)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, t.Context())
		h.RegisterManifest(childManifest)
		h.RegisterManifest(parentManifest)

		before := countCoordinatorRequests(h.LLM.Requests())
		testutil.FailErr(t, "RecoverOpenRuns boot 2", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		if got := countCoordinatorRequests(h.LLM.Requests()) - before; got != 0 {
			t.Fatalf("boot 2 post-child coordinator requests = %d, want 0", got)
		}
	})
}

func TestOrphanRecoverySparesOwedDeliveryAndHostObligation(t *testing.T) {
	t.Run("owed_delivery_spared", func(t *testing.T) {
		h := BuildForTest(t, WithRecordingLLM())
		limits := &enabledLoopLimits{}
		limits.enabled.Store(false)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, t.Context())
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, "orphan-owed"))
		testutil.FailErr(t, "create session", err)
		h.RegisterManifest(phaseDeliveryPromptManifest())
		run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "phase-delivery-boot", WorkflowVersion: "1.0.0", Request: "go", OperationID: "op-boot-delivery-1",
		})
		testutil.FailErr(t, "StartHuman", err)

		h.Workflows.Manager.Recovery.Before = time.Now().UTC().Add(time.Hour)
		testutil.FailErr(t, "ReconcileOrphanedRuns", h.Workflows.Manager.Recovery.ReconcileOrphanedRuns(ctx, sess.ID))
		after, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "get run", err)
		if after.Status != api.WorkflowRunStatusRunning {
			t.Fatalf("owed run status = %s, want running", after.Status)
		}
	})

	t.Run("host_obligation_spared_and_abandoned_interrupted", func(t *testing.T) {
		h := BuildForTest(t, WithRecordingLLM())
		limits := &enabledLoopLimits{}
		limits.enabled.Store(false)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, t.Context())
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, "orphan-ob"))
		testutil.FailErr(t, "create session", err)

		pendingOb := &stubObligationKind{
			kind:   "scan",
			status: api.WorkflowRunObligation{Kind: "scan", Status: api.ObligationStatusPending},
		}
		h.Workflows.Manager.Obligations.Register(pendingOb)
		h.RegisterManifest(workflowdef.Manifest{
			ID:       "orphan-ob-flow",
			Version:  "1.0.0",
			Name:     "Orphan Obligation Flow",
			Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "go"},
			Phases:   []string{"ingest", "done"},
			Controls: workflowdef.ManifestControls{},
			PhaseDefs: []workflowdef.PhaseDef{
				{
					ID:            "ingest",
					ActivityLabel: "Ingest",
					CompleteWhen:  "gates_satisfied",
					Gates:         []string{workflowdef.ObligationGateLeaf("scan")},
					OnEnter: workflowdef.PhaseOnEnter{
						Obligations: []workflowdef.ObligationDef{{Kind: "scan", Params: map[string]any{"categories": []any{"security"}}}},
					},
					Next: "done",
				},
				{ID: "done", ActivityLabel: "Done", Terminal: true},
			},
		})
		run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "orphan-ob-flow", WorkflowVersion: "1.0.0", Request: "go",
		})
		testutil.FailErr(t, "StartHuman", err)
		// Clear WakeOwed so ONLY the open host obligation keeps it alive.
		testutil.FailErr(t, "ack phase entry", h.Workflows.Manager.Children.AcknowledgePhaseEntry(ctx, run.ID, 1, "ingest"))

		h.Workflows.Manager.Recovery.Before = time.Now().UTC().Add(time.Hour)
		testutil.FailErr(t, "ReconcileOrphanedRuns with obligation", h.Workflows.Manager.Recovery.ReconcileOrphanedRuns(ctx, sess.ID))
		after, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "get run with obligation", err)
		if after.Status != api.WorkflowRunStatusRunning {
			t.Fatalf("host-obligation-held run status = %s, want running", after.Status)
		}

		// Once the host obligation is no longer held and WakeOwed is false, the abandoned run is interrupted.
		pendingOb.status.Status = api.ObligationStatusComplete
		testutil.FailErr(t, "ReconcileOrphanedRuns abandoned", h.Workflows.Manager.Recovery.ReconcileOrphanedRuns(ctx, sess.ID))
		abandoned, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "get abandoned run", err)
		if abandoned.Status != api.WorkflowRunStatusInterrupted {
			t.Fatalf("abandoned run status = %s, want interrupted", abandoned.Status)
		}
	})
}
