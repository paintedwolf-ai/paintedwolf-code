package wiring

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type failActiveBySessionRepo struct {
	runstate.RunsRepository
	fail *atomic.Bool
	err  error
}

func (f *failActiveBySessionRepo) ActiveBySession(ctx context.Context, sessionID string) (*api.WorkflowRun, error) {
	if f.fail != nil && f.fail.Load() {
		return nil, f.err
	}
	return f.RunsRepository.ActiveBySession(ctx, sessionID)
}

func countCoordinatorRequests(reqs []modelcall.CompletionRequest) int {
	n := 0
	for _, r := range reqs {
		if len(r.Tools) > 0 {
			n++
		}
	}
	return n
}

func setupClaimedRevisionFlow(t *testing.T, projectName string) (*Harness, *enabledLoopLimits, *api.Session, *api.WorkflowRun) {
	t.Helper()
	h := BuildForTest(t, WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(false)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, projectName)
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	h.RegisterManifest(workflowdef.Manifest{
		ID: "claimed-rev-flow", Version: "1.0.0", Name: "Claimed Revision Flow",
		Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "go"},
		Phases:   []string{"start", "mid", "final", "done"},
		Controls: workflowdef.ManifestControls{},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "start", ActivityLabel: "Start", Next: "done",
				Transitions: []workflowdef.PhaseTransitionDef{{ID: "to_mid", To: "mid", Actors: []string{workflowdef.TransitionActorHuman}}},
			},
			{
				ID: "mid", ActivityLabel: "Mid", Next: "done",
				OnEnter:     workflowdef.PhaseOnEnter{PromptCoordinator: true},
				Transitions: []workflowdef.PhaseTransitionDef{{ID: "to_final", To: "final", Actors: []string{workflowdef.TransitionActorHuman}}},
			},
			{
				ID: "final", ActivityLabel: "Final",
				OnEnter: workflowdef.PhaseOnEnter{PromptCoordinator: true},
				Next:    "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})
	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "claimed-rev-flow", WorkflowVersion: "1.0.0", Request: "go",
	})
	testutil.FailErr(t, "StartHuman", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	return h, limits, sess, run
}

func TestClaimedRevisionWakeOrderingAndRecovery(t *testing.T) {
	t.Run("order_1_stale_callback_after_newer_claim_before_prompt_runs", testClaimedRevisionOrder1)
	t.Run("order_2_claimed_revision_pauses_before_active_read_while_newer_commits", testClaimedRevisionOrder2)
	t.Run("failed_current_read_allows_recovery_without_regressing_gate", testClaimedRevisionFailedReadRecovery)
	t.Run("stale_entry_bookkeeping_after_intervening_single_transition", testStaleEntryBookkeepingAfterSingleTransition)
	t.Run("stale_entry_bookkeeping_after_same_phase_reentry", testStaleEntryBookkeepingAfterSamePhaseReentry)
}

func testClaimedRevisionOrder1(t *testing.T) {
	h, limits, sess, run := setupClaimedRevisionFlow(t, "claimed-rev-order1")
	ctx := h.OwnerCtx(t, t.Context())
	limits.enabled.Store(true)

	// Hold LLM responses so R+1's prompt has not run yet when stale R resumes.
	releaseLLM := h.Recording.HoldResponses()
	defer releaseLLM()

	origEnter := h.Workflows.Manager.Phases.PhaseEnterHook
	midPaused := make(chan struct{})
	releaseMid := make(chan struct{})
	h.Workflows.Manager.Phases.PhaseEnterHook = func(hCtx context.Context, rc *workflowphases.RunContext, def workflowdef.PhaseDef) error {
		if rc != nil && rc.Phase == "mid" {
			close(midPaused)
			<-releaseMid
		}
		if origEnter != nil {
			return origEnter(hCtx, rc, def)
		}
		return nil
	}

	seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	reqCountBefore := countCoordinatorRequests(h.Recording.AllRequests())

	midDone := make(chan error, 1)
	go func() {
		_, err := h.Workflows.Manager.Phases.FireTransition(ctx, run.ID, "to_mid", workflowdef.TransitionActorHuman)
		midDone <- err
	}()
	// Wait until R committed mid and paused after releasing the run lock, before WakePhase.
	<-midPaused

	// Commit R+1 (final) and let it reach WakePhase and queue its prompt while LLM responses remain held.
	finalRun, err := h.Workflows.Manager.Phases.FireTransition(ctx, run.ID, "to_final", workflowdef.TransitionActorHuman)
	testutil.FailErr(t, "FireTransition to_final", err)
	if finalRun.CurrentPhase != "final" {
		t.Fatalf("finalRun phase = %q, want final", finalRun.CurrentPhase)
	}

	// Release stale R before R+1's prompt finishes running.
	close(releaseMid)
	testutil.FailErr(t, "stale FireTransition to_mid", <-midDone)

	// A subsequent ReconcileRun must not claim or wake R+1 again.
	_, err = h.Workflows.Manager.Children.ReconcileRun(ctx, run.ID)
	testutil.FailErr(t, "ReconcileRun after stale R", err)

	releaseLLM()
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
	if len(wakes) != 1 {
		t.Fatalf("wakes = %d (%+v), want exactly 1 for final revision %d", len(wakes), wakes, finalRun.Revision)
	}
	if wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.PhaseID != "final" || wakes[0].PhaseEntryPrompt.EntryID != finalRun.Revision {
		t.Fatalf("wake PhaseEntryPrompt = %+v, want phase=final revision=%d", wakes[0].PhaseEntryPrompt, finalRun.Revision)
	}
	if wakes[0].State != api.WakeStateDelivered {
		t.Fatalf("wake state = %q, want delivered", wakes[0].State)
	}
	if got := countCoordinatorRequests(h.Recording.AllRequests()) - reqCountBefore; got != 1 {
		t.Fatalf("delivered coordinator LLM requests = %d, want 1", got)
	}
}

func testClaimedRevisionOrder2(t *testing.T) {
	h, limits, sess, run := setupClaimedRevisionFlow(t, "claimed-rev-order2")
	ctx := h.OwnerCtx(t, t.Context())
	limits.enabled.Store(true)

	origEnsure := h.Workflows.Manager.Children.EnsurePhaseWork
	midClaimed := make(chan struct{})
	releaseMidEnsure := make(chan struct{})
	finalReadyToWake := make(chan struct{})
	releaseFinalWake := make(chan struct{})

	h.Workflows.Manager.Children.EnsurePhaseWork = func(eCtx context.Context, r *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if r != nil && r.CurrentPhase == "mid" {
			// R has already claimed its revision in runRevisionGate and pauses
			// before EnsureWorkflowPhaseActive reads ActiveBySession.
			close(midClaimed)
			<-releaseMidEnsure
		}
		return origEnsure(eCtx, r, req)
	}
	origEnter := h.Workflows.Manager.Phases.PhaseEnterHook
	h.Workflows.Manager.Phases.PhaseEnterHook = func(hCtx context.Context, rc *workflowphases.RunContext, def workflowdef.PhaseDef) error {
		if rc != nil && rc.Phase == "final" {
			// R+1 has committed in the DB; pause it before WakePhase so R runs
			// EnsureWorkflowPhaseActive first against DB revision R+1.
			close(finalReadyToWake)
			<-releaseFinalWake
		}
		if origEnter != nil {
			return origEnter(hCtx, rc, def)
		}
		return nil
	}

	seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	reqCountBefore := countCoordinatorRequests(h.Recording.AllRequests())

	midDone := make(chan error, 1)
	go func() {
		_, err := h.Workflows.Manager.Phases.FireTransition(ctx, run.ID, "to_mid", workflowdef.TransitionActorHuman)
		midDone <- err
	}()
	<-midClaimed

	finalDone := make(chan *api.WorkflowRun, 1)
	finalErr := make(chan error, 1)
	go func() {
		r, err := h.Workflows.Manager.Phases.FireTransition(ctx, run.ID, "to_final", workflowdef.TransitionActorHuman)
		finalDone <- r
		finalErr <- err
	}()
	<-finalReadyToWake

	// Release R while DB is already at R+1 and R+1 has not yet woken: R must NOT wake or deliver R+1.
	close(releaseMidEnsure)
	testutil.FailErr(t, "stale R FireTransition", <-midDone)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	if staleWakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore); len(staleWakes) != 0 {
		t.Fatalf("stale R emitted wakes while DB at R+1: %+v, want 0", staleWakes)
	}

	// Now release R+1: R+1 claims its own revision and delivers exactly once.
	close(releaseFinalWake)
	finalRun := <-finalDone
	testutil.FailErr(t, "R+1 FireTransition", <-finalErr)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	_, err := h.Workflows.Manager.Children.ReconcileRun(ctx, run.ID)
	testutil.FailErr(t, "ReconcileRun after R+1", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
	if len(wakes) != 1 {
		t.Fatalf("wakes = %d (%+v), want exactly 1 for final revision %d", len(wakes), wakes, finalRun.Revision)
	}
	if wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.PhaseID != "final" || wakes[0].PhaseEntryPrompt.EntryID != finalRun.Revision {
		t.Fatalf("wake PhaseEntryPrompt = %+v, want phase=final revision=%d", wakes[0].PhaseEntryPrompt, finalRun.Revision)
	}
	if got := countCoordinatorRequests(h.Recording.AllRequests()) - reqCountBefore; got != 1 {
		t.Fatalf("delivered coordinator LLM requests = %d, want 1", got)
	}
}

func testClaimedRevisionFailedReadRecovery(t *testing.T) {
	h, limits, sess, run := setupClaimedRevisionFlow(t, "claimed-rev-failed-read")
	ctx := h.OwnerCtx(t, t.Context())
	limits.enabled.Store(true)

	midRun, err := h.Workflows.Manager.Phases.FireTransition(ctx, run.ID, "to_mid", workflowdef.TransitionActorHuman)
	testutil.FailErr(t, "FireTransition to_mid", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	readErr := errors.New("active run read failed")
	var failActive atomic.Bool
	failActive.Store(true)
	h.Workflows.Manager.Store.Runs = &failActiveBySessionRepo{
		RunsRepository: h.Workflows.Manager.Store.Runs,
		fail:           &failActive,
		err:            readErr,
	}

	seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	reqCountBefore := countCoordinatorRequests(h.Recording.AllRequests())

	// Transition to final (R+1) fails its current read after committing and claiming R+1.
	if _, err := h.Workflows.Manager.Phases.FireTransition(ctx, run.ID, "to_final", workflowdef.TransitionActorHuman); !errors.Is(err, readErr) {
		t.Fatalf("FireTransition to_final err = %v, want %v", err, readErr)
	}
	failActive.Store(false)

	// While R+1 is unclaimed after failure, an obsolete WakePhase for R must not regress the gate or emit a wake.
	testutil.FailErr(t, "obsolete WakePhase for mid", h.Workflows.Manager.Children.WakePhase(ctx, midRun, midRun.Revision))
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	if staleWakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore); len(staleWakes) != 0 {
		t.Fatalf("obsolete WakePhase after failed R+1 emitted wakes: %+v, want 0", staleWakes)
	}

	// Recovery via ReconcileRun must reclaim R+1 and deliver its prompt once.
	finalRun, err := h.Workflows.Manager.Children.ReconcileRun(ctx, run.ID)
	testutil.FailErr(t, "ReconcileRun recovery for final", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
	if len(wakes) != 1 {
		t.Fatalf("recovered wakes = %d (%+v), want 1 for final revision %d", len(wakes), wakes, finalRun.Revision)
	}
	if wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.PhaseID != "final" || wakes[0].PhaseEntryPrompt.EntryID != finalRun.Revision {
		t.Fatalf("recovered PhaseEntryPrompt = %+v, want phase=final revision=%d", wakes[0].PhaseEntryPrompt, finalRun.Revision)
	}
	if wakes[0].State != api.WakeStateDelivered {
		t.Fatalf("recovered wake state = %q, want delivered", wakes[0].State)
	}
	if got := countCoordinatorRequests(h.Recording.AllRequests()) - reqCountBefore; got != 1 {
		t.Fatalf("recovered coordinator LLM requests = %d, want 1", got)
	}

	// A second ReconcileRun emits 0 additional wakes.
	_, err = h.Workflows.Manager.Children.ReconcileRun(ctx, run.ID)
	testutil.FailErr(t, "second ReconcileRun", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	if after := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore); len(after) != 1 {
		t.Fatalf("wakes after second ReconcileRun = %d, want 1", len(after))
	}
}

type barrierPhaseReviews struct {
	next      workflowphases.PhaseReviews
	targetRev int64
	paused    chan struct{}
	release   chan struct{}
}

func (b *barrierPhaseReviews) StampEvidence(ctx context.Context, run *api.WorkflowRun, entryID int64) error {
	if run != nil && entryID == b.targetRev {
		close(b.paused)
		<-b.release
	}
	if b.next != nil {
		return b.next.StampEvidence(ctx, run, entryID)
	}
	return nil
}

func testStaleEntryBookkeepingAfterSingleTransition(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(false)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "stale-bookkeeping-single")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	h.RegisterManifest(workflowdef.Manifest{
		ID: "stale-bookkeeping-flow", Version: "1.0.0", Name: "Stale Bookkeeping Flow",
		Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "go"},
		Phases:   []string{"start", "mid", "final", "done"},
		Controls: workflowdef.ManifestControls{},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "start", ActivityLabel: "Start", Next: "done",
				Transitions: []workflowdef.PhaseTransitionDef{{ID: "to_mid", To: "mid", Actors: []string{workflowdef.TransitionActorHuman}}},
			},
			{
				ID: "mid", ActivityLabel: "Mid", Next: "done",
				ReviewLoop:  &workflowdef.ReviewLoopDef{EvidenceKey: "mid_review"},
				OnEnter:     workflowdef.PhaseOnEnter{PromptCoordinator: true},
				Transitions: []workflowdef.PhaseTransitionDef{{ID: "to_final", To: "final", Actors: []string{workflowdef.TransitionActorHuman}}},
			},
			{
				ID: "final", ActivityLabel: "Final", Next: "done",
				OnEnter: workflowdef.PhaseOnEnter{PromptCoordinator: true},
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})
	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "stale-bookkeeping-flow", WorkflowVersion: "1.0.0", Request: "go",
	})
	testutil.FailErr(t, "StartHuman", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	midRev := run.Revision + 1
	paused := make(chan struct{})
	release := make(chan struct{})
	h.Workflows.Manager.Phases.Entries.Reviews = &barrierPhaseReviews{
		next:      h.Workflows.Manager.Phases.Entries.Reviews,
		targetRev: midRev,
		paused:    paused,
		release:   release,
	}
	var observedMidRCRev atomic.Int64
	origEnter := h.Workflows.Manager.Phases.PhaseEnterHook
	h.Workflows.Manager.Phases.PhaseEnterHook = func(hCtx context.Context, rc *workflowphases.RunContext, def workflowdef.PhaseDef) error {
		if rc != nil && rc.Phase == "mid" {
			observedMidRCRev.Store(rc.EntryID)
		}
		if origEnter != nil {
			return origEnter(hCtx, rc, def)
		}
		return nil
	}

	limits.enabled.Store(true)
	seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	reqCountBefore := countCoordinatorRequests(h.Recording.AllRequests())

	midDone := make(chan error, 1)
	go func() {
		_, fErr := h.Workflows.Manager.Phases.FireTransition(ctx, run.ID, "to_mid", workflowdef.TransitionActorHuman)
		midDone <- fErr
	}()
	// Wait until mid (R) committed and paused right before StampEvidence.
	<-paused

	// Commit an intervening single transition to final (R+1) and let it deliver.
	finalRun, err := h.Workflows.Manager.Phases.FireTransition(ctx, run.ID, "to_final", workflowdef.TransitionActorHuman)
	testutil.FailErr(t, "FireTransition to_final", err)
	if finalRun.Revision != midRev+1 {
		t.Fatalf("finalRun revision = %d, want %d (R+1)", finalRun.Revision, midRev+1)
	}
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	h.Sessions.Manager.Runner.Coordinator.Kicks().ClearPending(sess.ID)

	// Release stale mid (R): StampEvidence must NOT adopt R+1, must NOT queue
	// obsolete guidance, and must NOT emit a second wake.
	close(release)
	testutil.FailErr(t, "stale FireTransition to_mid", <-midDone)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	if got := observedMidRCRev.Load(); got != midRev {
		t.Fatalf("stale mid RunContext.Revision = %d, want %d (must not adopt R+1=%d)", got, midRev, finalRun.Revision)
	}
	if kickID, ok := h.Sessions.Manager.Runner.Coordinator.Kicks().PeekPendingKickID(sess.ID); ok {
		t.Fatalf("stale mid queued obsolete guidance kick %q", kickID)
	}
	wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
	if len(wakes) != 1 || wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.PhaseID != "final" || wakes[0].PhaseEntryPrompt.EntryID != finalRun.Revision {
		t.Fatalf("wakes = %+v, want 1 wake for final revision %d", wakes, finalRun.Revision)
	}
	if got := countCoordinatorRequests(h.Recording.AllRequests()) - reqCountBefore; got != 1 {
		t.Fatalf("delivered coordinator LLM requests = %d, want 1", got)
	}
}

func testStaleEntryBookkeepingAfterSamePhaseReentry(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(false)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "stale-bookkeeping-reenter")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	h.RegisterManifest(workflowdef.Manifest{
		ID: "stale-reenter-flow", Version: "1.0.0", Name: "Stale Reenter Flow",
		Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "go"},
		Phases:   []string{"start", "review", "done"},
		Controls: workflowdef.ManifestControls{},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "start", ActivityLabel: "Start", Next: "done",
				Transitions: []workflowdef.PhaseTransitionDef{{ID: "to_review", To: "review", Actors: []string{workflowdef.TransitionActorHuman}}},
			},
			{
				ID: "review", ActivityLabel: "Review", Next: "done",
				ReviewLoop:  &workflowdef.ReviewLoopDef{EvidenceKey: "loop_review"},
				OnEnter:     workflowdef.PhaseOnEnter{PromptCoordinator: true},
				Transitions: []workflowdef.PhaseTransitionDef{{ID: "reenter_review", To: "review", Actors: []string{workflowdef.TransitionActorHuman}}},
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})
	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "stale-reenter-flow", WorkflowVersion: "1.0.0", Request: "go",
	})
	testutil.FailErr(t, "StartHuman", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	firstRev := run.Revision + 1
	paused := make(chan struct{})
	release := make(chan struct{})
	h.Workflows.Manager.Phases.Entries.Reviews = &barrierPhaseReviews{
		next:      h.Workflows.Manager.Phases.Entries.Reviews,
		targetRev: firstRev,
		paused:    paused,
		release:   release,
	}
	var enterRevs []int64
	origEnter := h.Workflows.Manager.Phases.PhaseEnterHook
	h.Workflows.Manager.Phases.PhaseEnterHook = func(hCtx context.Context, rc *workflowphases.RunContext, def workflowdef.PhaseDef) error {
		if rc != nil && rc.Phase == "review" {
			enterRevs = append(enterRevs, rc.EntryID)
		}
		if origEnter != nil {
			return origEnter(hCtx, rc, def)
		}
		return nil
	}

	limits.enabled.Store(true)
	seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	reqCountBefore := countCoordinatorRequests(h.Recording.AllRequests())

	firstDone := make(chan error, 1)
	go func() {
		_, fErr := h.Workflows.Manager.Phases.FireTransition(ctx, run.ID, "to_review", workflowdef.TransitionActorHuman)
		firstDone <- fErr
	}()
	// Wait until first review entry (R) paused right before StampEvidence.
	<-paused

	// Commit an intervening same-phase reentry (R+1) and let it deliver.
	reentered, err := h.Workflows.Manager.Phases.FireTransition(ctx, run.ID, "reenter_review", workflowdef.TransitionActorHuman)
	testutil.FailErr(t, "FireTransition reenter_review", err)
	if reentered.Revision != firstRev+1 {
		t.Fatalf("reentered revision = %d, want %d (R+1)", reentered.Revision, firstRev+1)
	}
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	reqCountAfterReentered := countCoordinatorRequests(h.Recording.AllRequests())
	if reqCountAfterReentered <= reqCountBefore {
		t.Fatalf("reentered review delivered %d coordinator LLM requests, want >= 1", reqCountAfterReentered-reqCountBefore)
	}
	h.Sessions.Manager.Runner.Coordinator.Kicks().ClearPending(sess.ID)

	// Release stale first entry (R): must NOT adopt R+1, must NOT queue
	// duplicate guidance, and must NOT emit a duplicate wake.
	close(release)
	testutil.FailErr(t, "stale FireTransition to_review", <-firstDone)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	if len(enterRevs) != 2 || enterRevs[0] != reentered.Revision || enterRevs[1] != firstRev {
		t.Fatalf("review PhaseEnterHook revisions = %v, want [%d %d]", enterRevs, reentered.Revision, firstRev)
	}
	if kickID, ok := h.Sessions.Manager.Runner.Coordinator.Kicks().PeekPendingKickID(sess.ID); ok {
		t.Fatalf("stale review entry queued duplicate guidance kick %q", kickID)
	}
	wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
	if len(wakes) != 1 || wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.PhaseID != "review" || wakes[0].PhaseEntryPrompt.EntryID != reentered.Revision {
		t.Fatalf("wakes = %+v, want 1 wake for reentered review revision %d", wakes, reentered.Revision)
	}
	if got := countCoordinatorRequests(h.Recording.AllRequests()); got != reqCountAfterReentered {
		t.Fatalf("stale review entry triggered %d extra coordinator LLM requests, want 0", got-reqCountAfterReentered)
	}
}

type stubObligationKind struct {
	name         string
	status       atomic.Value
	onEnterErr   error
	onEnterCalls atomic.Int32
	onEnterHook  func()
}

func (s *stubObligationKind) Kind() string                          { return s.name }
func (s *stubObligationKind) ValidateParams(_ map[string]any) error { return nil }

func (s *stubObligationKind) OnPhaseEnter(_ context.Context, _ *api.WorkflowRun, _ int64, _ string, _ map[string]any) error {
	s.onEnterCalls.Add(1)
	if s.onEnterHook != nil {
		s.onEnterHook()
	}
	return s.onEnterErr
}

func (s *stubObligationKind) Status(_ context.Context, _, _ string) (api.WorkflowRunObligation, error) {
	if v, ok := s.status.Load().(string); ok {
		return api.WorkflowRunObligation{Status: v}, nil
	}
	return api.WorkflowRunObligation{Status: api.ObligationStatusPending}, nil
}

type failingWriteStateRepo struct {
	runstate.StateRepository
	fail *atomic.Bool
	err  error
}

func (f *failingWriteStateRepo) UpdateVars(ctx context.Context, run *api.WorkflowRun, projectDir string, vars map[string]any) error {
	if f.fail != nil && f.fail.Load() {
		return f.err
	}
	return f.StateRepository.UpdateVars(ctx, run, projectDir, vars)
}

type failingVarsRunsRepo struct {
	runstate.RunsRepository
	fail *atomic.Bool
	err  error
}

func (f *failingVarsRunsRepo) GetScaffoldVars(ctx context.Context, runID string) (map[string]any, error) {
	if f.fail != nil && f.fail.Load() {
		return nil, f.err
	}
	return f.RunsRepository.GetScaffoldVars(ctx, runID)
}

func TestPhaseEntryContinuationHandoffs(t *testing.T) {
	t.Run("shipped_plan_approved_during_live_turn_delivers_child_boot_once", testShippedPlanApprovedDuringLiveTurn)
	t.Run("no_advance_approval_does_not_cancel_live_turn", testNoAdvanceApprovalDoesNotCancelLiveTurn)
	t.Run("survey_start_during_live_turn_through_scan_completion_delivers_plan_once", testSurveyStartDuringLiveTurnDeliversPlanOnce)
	t.Run("person_stop_between_host_cancel_and_settlement_wins", testPersonStopBetweenHostCancelAndSettlementWins)
	t.Run("person_stop_after_settlement_before_restart_wins", testPersonStopAfterSettlementBeforeRestartWins)
	t.Run("person_stop_overtaking_delayed_settlement_wins_and_next_turn_is_independent", testPersonStopOvertakingDelayedSettlementWinsAndNextTurnIsIndependent)
	t.Run("intervening_same_phase_write_preserves_entry_wake_and_obligation_failure", testInterveningSamePhaseWritePreservesWakeAndObligationFailure)
	t.Run("initial_entry_read_failure_after_bookkeeping_write_recovers_once", testInitialEntryReadFailureAfterBookkeepingWriteRecoversOnce)
	t.Run("pending_request_answer_keeps_single_entry_id_and_real_advance_keeps_its_own", testPendingRequestAnswerEntryIdentityAndRealAdvance)
	t.Run("pending_request_same_phase_auto_reentry_delivers_once_with_post_advance_entry", testPendingRequestSamePhaseAutoReentryDeliversOnce)
}

func testShippedPlanApprovedDuringLiveTurn(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(false)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "shipped-plan-live-turn")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureSpec}, dir)
	testutil.FailErr(t, "create session", err)

	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "Ship the feature",
	})
	testutil.FailErr(t, "StartHuman plan", err)
	content := conditionstest.PlanWithTasks
	_, err = h.Workflows.Blueprints.Update(ctx, sess.ProjectID, run.BlueprintPath, &content, nil)
	testutil.FailErr(t, "write plan blueprint", err)

	// Advance shipped plan from research -> expand -> approve with gates satisfied.
	vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "read plan vars", err)
	for _, gate := range []string{"research_satisfied", "plan_stub_valid"} {
		vars = runstate.SetGateSatisfied(vars, gate, true)
	}
	testutil.FailErr(t, "seed plan gates", h.Workflows.Manager.Store.State.UpdateVars(ctx, run, dir, vars))
	run, err = h.Workflows.Manager.Phases.Advance(ctx, run.ID)
	testutil.FailErr(t, "advance shipped plan from research", err)
	if run.CurrentPhase != "approve" {
		run, err = h.Workflows.Manager.Phases.TryAutoAdvanceThroughCommittedGates(ctx, run.ID, 6)
		testutil.FailErr(t, "advance shipped plan to approve", err)
	}
	if run.CurrentPhase != "approve" {
		t.Fatalf("shipped plan phase = %q, want approve", run.CurrentPhase)
	}
	bp, err := h.Workflows.Blueprints.Get(ctx, sess.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "get plan blueprint", err)
	digest := workflowdef.HashBlueprintContent(bp.Content)

	// Start a live coordinator turn before approval and hold its LLM response.
	release := h.Recording.HoldResponses()
	defer release()
	limits.enabled.Store(true)
	preDone := make(chan error, 1)
	go func() {
		_, pErr := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "finishing my plan summary")
		preDone <- pErr
	}()
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancelWait()
	_, err = awaitCoordinatorRequest(waitCtx, h.Recording, 0)
	testutil.FailErr(t, "await pre-approval request", err)

	seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	reqCountBefore := countCoordinatorRequests(h.Recording.AllRequests())
	current, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload plan run", err)

	approved, err := h.Workflows.Manager.Approvals.ApprovePlan(ctx, sess.ProjectID, run.BlueprintPath, dir, run.ID, current.Revision, digest)
	testutil.FailErr(t, "ApprovePlan shipped plan", err)
	if approved.CurrentPhase != "execute" || approved.Status != api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("approved parent = (%q, %q), want (execute, paused_on_child)", approved.CurrentPhase, approved.Status)
	}
	child, err := h.Workflows.Manager.Store.Runs.LatestChildByParentRunID(ctx, run.ID)
	testutil.FailErr(t, "get child implement run", err)
	if child == nil || child.WorkflowID != "implement" || child.CurrentPhase != "boot" {
		t.Fatalf("child run = %+v, want implement/boot", child)
	}
	// Initial child entry keeps EntryID=1 across consecutive same-entry writes.
	_, committed1, err := h.Workflows.Manager.Vars.StampForPhaseEntry(ctx, child.ID, 1, "boot", func(_ context.Context, _ *api.WorkflowRun, v map[string]any) (map[string]any, bool, error) {
		return runstate.SetHostVar(v, "boot.first_write", "ok"), true, nil
	})
	testutil.FailErr(t, "child initial entry first write", err)
	_, committed2, err := h.Workflows.Manager.Vars.StampForPhaseEntry(ctx, child.ID, 1, "boot", func(_ context.Context, _ *api.WorkflowRun, v map[string]any) (map[string]any, bool, error) {
		return runstate.SetHostVar(v, "boot.second_write", "ok"), true, nil
	})
	testutil.FailErr(t, "child initial entry second write", err)
	if !committed1 || !committed2 {
		t.Fatalf("child initial entry writes committed=(%v, %v), want (true, true)", committed1, committed2)
	}
	childAfter, err := h.Workflows.Manager.Store.Runs.Get(ctx, child.ID)
	testutil.FailErr(t, "reload child after writes", err)
	childVars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, child.ID)
	testutil.FailErr(t, "read child vars after writes", err)
	if wake := runstate.PhaseWakeFromVars(childVars, childAfter); wake.EntryID != 1 || wake.Kind != runstate.PhaseWakeEntry {
		t.Fatalf("child initial wake after writes = %+v, want EntryID=1 Kind=entry", wake)
	}

	// Request 1 must reach the model for child implement/boot while responses are still held.
	_, err = awaitCoordinatorRequest(waitCtx, h.Recording, 1)
	if err != nil {
		wakes := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot()
		head, _ := h.Store.Turns.LatestTurnHeadState(ctx, sess.ID)
		t.Fatalf("await child implement/boot request: %v (reqs=%d running=%v head=%+v wakes=%+v)",
			err, len(h.Recording.AllRequests()), h.Sessions.Manager.Runner.Execution.Running(sess.ID), head, wakes)
	}
	release()
	select {
	case preErr := <-preDone:
		if preErr == nil {
			t.Fatal("expected pre-approval turn to be canceled by ApprovePlan")
		}
	case <-waitCtx.Done():
		t.Fatal("timed out waiting for canceled pre-approval turn to unwind")
	}
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
	delivered := 0
	for _, w := range wakes {
		if w.State == api.WakeStateDelivered {
			delivered++
		}
	}
	if delivered != 1 {
		t.Fatalf("child boot delivered wakes = %d (all=%+v), want 1", delivered, wakes)
	}
	if got := countCoordinatorRequests(h.Recording.AllRequests()) - reqCountBefore; got != 1 {
		t.Fatalf("child boot coordinator requests = %d, want 1", got)
	}

	// Replay ApprovePlan must emit 0 additional wakes and never cancel a live turn.
	wakesBeforeReplay := len(wakes)
	_, err = h.Workflows.Manager.Approvals.ApprovePlan(ctx, sess.ProjectID, run.BlueprintPath, dir, run.ID, current.Revision, digest)
	testutil.FailErr(t, "replay ApprovePlan", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	if after := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore); len(after) != wakesBeforeReplay {
		t.Fatalf("wakes after ApprovePlan replay = %d, want %d", len(after), wakesBeforeReplay)
	}
	if got := countCoordinatorRequests(h.Recording.AllRequests()) - reqCountBefore; got != 1 {
		t.Fatalf("coordinator requests after ApprovePlan replay = %d, want 1", got)
	}
}

func testNoAdvanceApprovalDoesNotCancelLiveTurn(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(false)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "no-advance-approval")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	h.RegisterManifest(workflowdef.Manifest{
		ID: "two-gate-approval", Version: "1.0.0", Name: "Two Gate Approval",
		Request:   &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "Ship it"},
		Blueprint: &workflowdef.BlueprintDef{Path: ".paintedwolf/blueprints/two-gate.md"},
		Phases:    []string{"approve", "execute", "done"},
		Controls:  workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "approve", ActivityLabel: "Approve",
				HumanApproval: &workflowdef.HumanApprovalConfig{Readiness: "plan_stub_valid"},
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"human_approval", "second_unmet_gate"},
				Next:          "execute",
			},
			{ID: "execute", ActivityLabel: "Execute", OnEnter: workflowdef.PhaseOnEnter{PromptCoordinator: true}, Next: "done"},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})
	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "two-gate-approval", WorkflowVersion: "1.0.0", Request: "Ship it",
	})
	testutil.FailErr(t, "StartHuman", err)
	content := conditionstest.PlanWithTasks
	_, err = h.Workflows.Blueprints.Update(ctx, sess.ProjectID, run.BlueprintPath, &content, nil)
	testutil.FailErr(t, "write blueprint", err)
	bp, err := h.Workflows.Blueprints.Get(ctx, sess.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "get blueprint", err)

	release := h.Recording.HoldResponses()
	defer release()
	limits.enabled.Store(true)
	preDone := make(chan error, 1)
	go func() {
		_, pErr := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "live turn during non-advancing approval")
		preDone <- pErr
	}()
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancelWait()
	_, err = awaitCoordinatorRequest(waitCtx, h.Recording, 0)
	testutil.FailErr(t, "await live request", err)

	current, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload run", err)
	stayed, err := h.Workflows.Manager.Approvals.ApprovePlan(
		ctx, sess.ProjectID, run.BlueprintPath, dir, run.ID,
		current.Revision, workflowdef.HashBlueprintContent(bp.Content),
	)
	testutil.FailErr(t, "ApprovePlan non-advancing", err)
	if stayed.CurrentPhase != "approve" {
		t.Fatalf("phase after non-advancing approval = %q, want approve", stayed.CurrentPhase)
	}
	if !h.Sessions.Manager.Runner.Execution.Running(sess.ID) {
		t.Fatal("live turn was canceled even though approval did not advance the run")
	}

	// Releasing the LLM lets the live turn complete normally without error.
	release()
	select {
	case preErr := <-preDone:
		if preErr != nil {
			t.Fatalf("live turn err = %v, want nil (uninterrupted)", preErr)
		}
	case <-waitCtx.Done():
		t.Fatal("timed out waiting for live turn to finish")
	}
	head, err := h.Store.Turns.LatestTurnHeadState(ctx, sess.ID)
	testutil.FailErr(t, "read head state", err)
	if head.Status != store.TurnStatusComplete || head.ContinuationHandoff {
		t.Fatalf("head state = %+v, want complete without handoff", head)
	}
}

func testSurveyStartDuringLiveTurnDeliversPlanOnce(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(true)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "survey-live-turn")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureSpec}, dir)
	testutil.FailErr(t, "create session", err)

	kind := &stubObligationKind{name: "survey_scan"}
	kind.status.Store(api.ObligationStatusPending)
	h.Workflows.Manager.Obligations.Register(kind)
	condDeps := conditionstest.Dependencies()
	condDeps.ObligationResolvers = map[string]conditions.ObligationStatusReader{"survey_scan": kind}
	condReg, err := conditions.NewDefaultRegistry(condDeps)
	testutil.FailErr(t, "conditions registry", err)
	h.Workflows.Manager.SetConditionRegistry(condReg)

	h.RegisterManifest(workflowdef.Manifest{
		ID: "survey-handoff-flow", Version: "1.0.0", Name: "Survey Handoff Flow",
		Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "Survey the repo"},
		Phases:   []string{"ingest", "plan", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "ingest", ActivityLabel: "Ingest",
				OnEnter:      workflowdef.PhaseOnEnter{Obligations: []workflowdef.ObligationDef{{Kind: "survey_scan"}}},
				CompleteWhen: "gates_satisfied",
				Gates:        []string{workflowdef.ObligationGateLeaf("survey_scan")},
				Next:         "plan",
			},
			{
				ID: "plan", ActivityLabel: "Plan",
				OnEnter:      workflowdef.PhaseOnEnter{PromptCoordinator: true},
				CompleteWhen: "gates_satisfied",
				Gates:        []string{"plan_done"},
				Next:         "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})

	// Start a live turn before launching the survey workflow.
	release := h.Recording.HoldResponses()
	defer release()
	preDone := make(chan error, 1)
	go func() {
		_, pErr := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "unrelated turn before survey")
		preDone <- pErr
	}()
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancelWait()
	_, err = awaitCoordinatorRequest(waitCtx, h.Recording, 0)
	testutil.FailErr(t, "await pre-survey request", err)

	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "survey-handoff-flow", WorkflowVersion: "1.0.0", Request: "Survey the repo",
	})
	testutil.FailErr(t, "StartHuman survey", err)
	if run.CurrentPhase != "ingest" {
		t.Fatalf("survey phase = %q, want ingest", run.CurrentPhase)
	}
	select {
	case preErr := <-preDone:
		if preErr == nil {
			t.Fatal("expected pre-survey turn to be paused for host obligation")
		}
	case <-waitCtx.Done():
		head, _ := h.Store.Turns.LatestTurnHeadState(ctx, sess.ID)
		t.Fatalf("timed out waiting for pre-survey turn to be paused (running=%v head=%+v onEnterCalls=%d)",
			h.Sessions.Manager.Runner.Execution.Running(sess.ID), head, kind.onEnterCalls.Load())
	}
	head, err := h.Store.Turns.LatestTurnHeadState(ctx, sess.ID)
	testutil.FailErr(t, "read head after survey pause", err)
	if head.Status != store.TurnStatusInterrupted || !head.ContinuationHandoff {
		t.Fatalf("head after survey pause = %+v, want interrupted+handoff", head)
	}
	// Initial survey entry keeps EntryID=1 across consecutive same-entry writes.
	_, committed1, err := h.Workflows.Manager.Vars.StampForPhaseEntry(ctx, run.ID, 1, "ingest", func(_ context.Context, _ *api.WorkflowRun, v map[string]any) (map[string]any, bool, error) {
		return runstate.SetHostVar(v, "survey.first_write", "ok"), true, nil
	})
	testutil.FailErr(t, "survey initial entry first write", err)
	_, committed2, err := h.Workflows.Manager.Vars.StampForPhaseEntry(ctx, run.ID, 1, "ingest", func(_ context.Context, _ *api.WorkflowRun, v map[string]any) (map[string]any, bool, error) {
		return runstate.SetHostVar(v, "survey.second_write", "ok"), true, nil
	})
	testutil.FailErr(t, "survey initial entry second write", err)
	if !committed1 || !committed2 {
		t.Fatalf("survey initial entry writes committed=(%v, %v), want (true, true)", committed1, committed2)
	}
	surveyAfter, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload survey after writes", err)
	surveyVars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "read survey vars after writes", err)
	if wake := runstate.PhaseWakeFromVars(surveyVars, surveyAfter); wake.EntryID != 1 || wake.Kind != runstate.PhaseWakeEntry {
		t.Fatalf("survey initial wake after writes = %+v, want EntryID=1 Kind=entry", wake)
	}

	// Scan completes: RecordObligationTerminal advances ingest -> plan and plan delivers once.
	seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	reqCountBefore := countCoordinatorRequests(h.Recording.AllRequests())
	kind.status.Store(api.ObligationStatusComplete)
	release()
	testutil.FailErr(t, "RecordObligationTerminal", h.Workflows.Manager.Obligations.RecordObligationTerminal(ctx, run.ID, "survey_scan"))
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	updated, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload survey run", err)
	if updated.CurrentPhase != "plan" {
		t.Fatalf("survey phase after scan = %q, want plan", updated.CurrentPhase)
	}
	wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
	if len(wakes) != 1 || (wakes[0].State != api.WakeStateDelivered && (wakes[0].State != api.WakeStateConsumed || wakes[0].TurnID == "")) || wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.PhaseID != "plan" {
		t.Fatalf("survey plan wakes = %+v, want 1 delivered or consumed plan wake", wakes)
	}
	if got := countCoordinatorRequests(h.Recording.AllRequests()) - reqCountBefore; got != 1 {
		t.Fatalf("survey plan coordinator requests = %d, want 1", got)
	}
}

func testPersonStopBetweenHostCancelAndSettlementWins(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "stop-between-cancel-and-settle")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	gate := h.Sessions.Manager.Chats.Gate
	lt := execution.NewLifetime(gate)
	journal := execution.NewJournal(h.Store.Turns)
	journal.SetStopAuthority(lt, gate)

	turnExec, err := h.Store.Turns.BeginTurn(ctx, store.TurnStart{
		SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
	})
	testutil.FailErr(t, "begin turn", err)

	turnCtx := lt.Attach(ctx, sess.ID)
	// Step 1: host cancels for continuation (consumes the cancel callback).
	lt.CancelForContinuation(sess.ID)
	<-turnCtx.Done()
	runErr := context.Cause(turnCtx)
	if !lifecycle.IsHostContinuation(runErr) {
		t.Fatalf("cancel cause = %v, want host continuation", runErr)
	}

	// Step 2: person clicks Stop BEFORE the turn reaches Journal.Finish.
	lt.CancelByUser(sess.ID)

	// Step 3: turn settles via Journal.Finish -> real stop authority wins (handoff=0).
	testutil.FailErr(t, "Journal.Finish", journal.Finish(ctx, turnExec, "", nil, runErr))
	blocked, err := journal.HostTurnBlockedStatus(ctx, sess.ID)
	testutil.FailErr(t, "HostTurnBlockedStatus", err)
	if !blocked {
		t.Fatal("HostTurnBlockedStatus = false, want true because person stop intervened before settlement")
	}
	head, err := h.Store.Turns.LatestTurnHeadState(ctx, sess.ID)
	testutil.FailErr(t, "LatestTurnHeadState", err)
	if head.Status != store.TurnStatusInterrupted || head.ContinuationHandoff {
		t.Fatalf("head = %+v, want interrupted with handoff=false", head)
	}
}

func testPersonStopAfterSettlementBeforeRestartWins(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "stop-after-settle-before-restart")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	// Settle a turn with continuation_handoff=true.
	turnExec, err := h.Store.Turns.BeginTurn(ctx, store.TurnStart{
		SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
	})
	testutil.FailErr(t, "begin turn", err)
	testutil.FailErr(t, "settle with handoff", h.Store.Turns.SettleTurnWithHandoff(ctx, turnExec.Turn.ID, turnExec.Attempt.ID, store.TurnStatusInterrupted, true, "", "", "paused"))

	// Before person stop, a fresh journal (simulating restart) sees not blocked.
	restartedBeforeStop := execution.NewJournal(store.NewSQL(h.DB).Turns)
	blocked, err := restartedBeforeStop.HostTurnBlockedStatus(ctx, sess.ID)
	testutil.FailErr(t, "HostTurnBlockedStatus before stop", err)
	if blocked {
		t.Fatal("HostTurnBlockedStatus before person stop = true, want false")
	}

	// Person stops the session after settlement.
	testutil.FailErr(t, "Abort session", h.Sessions.Manager.Stops.Abort(ctx, sess.ID, "user stopped"))

	// After restart on the same SQLite DB, the person stop wins over the prior handoff.
	restartedAfterStop := execution.NewJournal(store.NewSQL(h.DB).Turns)
	blocked, err = restartedAfterStop.HostTurnBlockedStatus(ctx, sess.ID)
	testutil.FailErr(t, "HostTurnBlockedStatus after stop+restart", err)
	if !blocked {
		t.Fatal("HostTurnBlockedStatus after person stop + restart = false, want true")
	}
}

type pauseBeforeSettleTurns struct {
	execution.Turns
	targetTurnID string
	entered      chan struct{}
	release      chan struct{}
}

func (p *pauseBeforeSettleTurns) SettleTurnWithHandoff(
	ctx context.Context,
	turnID, attemptID string,
	status store.TurnStatus,
	continuationHandoff bool,
	finalOutputID, resultJSON, failure string,
) error {
	if turnID == p.targetTurnID && continuationHandoff {
		close(p.entered)
		<-p.release
	}
	return p.Turns.SettleTurnWithHandoff(ctx, turnID, attemptID, status, continuationHandoff, finalOutputID, resultJSON, failure)
}

func testPersonStopOvertakingDelayedSettlementWinsAndNextTurnIsIndependent(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "stop-overtakes-delayed-settlement")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	gate := h.Sessions.Manager.Chats.Gate
	lt := execution.NewLifetime(gate)
	turn1, err := h.Store.Turns.BeginTurn(ctx, store.TurnStart{
		SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
	})
	testutil.FailErr(t, "begin turn 1", err)

	pauseTurns := &pauseBeforeSettleTurns{
		Turns:        h.Store.Turns,
		targetTurnID: turn1.Turn.ID,
		entered:      make(chan struct{}),
		release:      make(chan struct{}),
	}
	journal := execution.NewJournal(pauseTurns)
	journal.SetStopAuthority(lt, gate)

	turn1Ctx := lt.Attach(ctx, sess.ID)
	lt.CancelForContinuation(sess.ID)
	<-turn1Ctx.Done()
	runErr1 := lifecycle.Interruption{Source: api.TurnCancellationSourceHost, Cause: context.Cause(turn1Ctx)}

	// Journal.Finish computes handoff=true and suspends right before SettleTurnWithHandoff writes.
	finishDone := make(chan error, 1)
	go func() {
		finishDone <- journal.Finish(ctx, turn1, "", nil, runErr1)
	}()
	<-pauseTurns.entered

	// Person stop completes while turn 1's row is still running.
	testutil.FailErr(t, "Abort session during delayed settlement", h.Sessions.Manager.Stops.Abort(ctx, sess.ID, "user stopped"))

	// Delayed Journal.Finish resumes and attempts FinishTurnHead with handoff=true.
	close(pauseTurns.release)
	testutil.FailErr(t, "delayed Journal.Finish", <-finishDone)

	// Across restart on the same SQLite DB, the person stop dominates.
	restarted := execution.NewJournal(store.NewSQL(h.DB).Turns)
	blocked, err := restarted.HostTurnBlockedStatus(ctx, sess.ID)
	testutil.FailErr(t, "HostTurnBlockedStatus after restart", err)
	if !blocked {
		t.Fatal("HostTurnBlockedStatus after stop overtaking delayed settlement = false, want true")
	}
	head1, err := store.NewSQL(h.DB).Turns.LatestTurnHeadState(ctx, sess.ID)
	testutil.FailErr(t, "LatestTurnHeadState turn 1", err)
	if head1.Status != store.TurnStatusInterrupted || head1.ContinuationHandoff {
		t.Fatalf("turn 1 head = %+v, want interrupted with handoff=false", head1)
	}

	// A later new turn in the same session is independent and can still hand off.
	turn2, err := h.Store.Turns.BeginTurn(ctx, store.TurnStart{
		SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
	})
	testutil.FailErr(t, "begin turn 2", err)
	turn2Ctx := lt.Attach(ctx, sess.ID)
	lt.CancelForContinuation(sess.ID)
	<-turn2Ctx.Done()
	runErr2 := lifecycle.Interruption{Source: api.TurnCancellationSourceHost, Cause: context.Cause(turn2Ctx)}
	testutil.FailErr(t, "Journal.Finish turn 2", journal.Finish(ctx, turn2, "", nil, runErr2))

	blocked2, err := restarted.HostTurnBlockedStatus(ctx, sess.ID)
	testutil.FailErr(t, "HostTurnBlockedStatus turn 2 after restart", err)
	if blocked2 {
		t.Fatal("HostTurnBlockedStatus for independent turn 2 = true, want false")
	}
	head2, err := store.NewSQL(h.DB).Turns.LatestTurnHeadState(ctx, sess.ID)
	testutil.FailErr(t, "LatestTurnHeadState turn 2", err)
	if head2.Status != store.TurnStatusInterrupted || !head2.ContinuationHandoff {
		t.Fatalf("turn 2 head = %+v, want interrupted with handoff=true", head2)
	}
}

func testInterveningSamePhaseWritePreservesWakeAndObligationFailure(t *testing.T) {
	h, limits, sess, run := setupClaimedRevisionFlow(t, "intervening-same-phase-write")
	ctx := h.OwnerCtx(t, t.Context())
	dir := sess.WorkspacePath
	limits.enabled.Store(true)

	// Part 1: Controlled intervening same-phase UpdateVars write between commit and WakePhase.
	origEnter := h.Workflows.Manager.Phases.PhaseEnterHook
	midEntered := make(chan struct{})
	releaseMid := make(chan struct{})
	h.Workflows.Manager.Phases.PhaseEnterHook = func(hCtx context.Context, rc *workflowphases.RunContext, def workflowdef.PhaseDef) error {
		if rc != nil && rc.Phase == "mid" {
			close(midEntered)
			<-releaseMid
		}
		if origEnter != nil {
			return origEnter(hCtx, rc, def)
		}
		return nil
	}

	seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	reqCountBefore := countCoordinatorRequests(h.Recording.AllRequests())

	midDone := make(chan *api.WorkflowRun, 1)
	midErr := make(chan error, 1)
	go func() {
		r, err := h.Workflows.Manager.Phases.FireTransition(ctx, run.ID, "to_mid", workflowdef.TransitionActorHuman)
		midDone <- r
		midErr <- err
	}()
	<-midEntered

	// Perform an unrelated same-phase var write that bumps run.Revision without transitioning phases.
	curMid, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload mid run", err)
	committedEntryID := curMid.Revision
	vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "read mid vars", err)
	vars = runstate.SetHostVar(vars, "unrelated.marker", "bumped")
	testutil.FailErr(t, "intervening same-phase UpdateVars", h.Workflows.Manager.Store.State.UpdateVars(ctx, curMid, dir, vars))
	if curMid.Revision != committedEntryID+1 {
		t.Fatalf("intervening write revision = %d, want %d", curMid.Revision, committedEntryID+1)
	}

	close(releaseMid)
	<-midDone
	testutil.FailErr(t, "FireTransition to_mid after intervening write", <-midErr)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
	if len(wakes) != 1 || wakes[0].State != api.WakeStateDelivered || wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.PhaseID != "mid" || wakes[0].PhaseEntryPrompt.EntryID != committedEntryID {
		t.Fatalf("wakes after intervening same-phase write = %+v, want 1 delivered wake for mid entry %d", wakes, committedEntryID)
	}
	if got := countCoordinatorRequests(h.Recording.AllRequests()) - reqCountBefore; got != 1 {
		t.Fatalf("delivered coordinator requests after intervening write = %d, want 1", got)
	}

	// Part 2: Obligation start failure with write error is surfaced and remains recoverable.
	obErr := errors.New("scan start failed before row")
	writeErr := errors.New("transient vars write failed")
	kind := &stubObligationKind{name: "fail_scan", onEnterErr: obErr}
	kind.status.Store(api.ObligationStatusEmpty)
	h.Workflows.Manager.Obligations.Register(kind)

	var failWrites atomic.Bool
	failWrites.Store(true)
	origVars := h.Workflows.Manager.Obligations.Vars
	h.Workflows.Manager.Obligations.Vars = runstate.NewVariables(
		h.Workflows.Manager.Store.Runs,
		&failingWriteStateRepo{StateRepository: h.Workflows.Manager.Store.State, fail: &failWrites, err: writeErr},
		h.Store.Sessions,
	)
	defer func() { h.Workflows.Manager.Obligations.Vars = origVars }()

	def := workflowdef.PhaseDef{
		ID:      "mid",
		OnEnter: workflowdef.PhaseOnEnter{Obligations: []workflowdef.ObligationDef{{Kind: "fail_scan"}}},
	}
	if err := h.Workflows.Manager.Obligations.TriggerOnEnter(ctx, curMid, committedEntryID, dir, def); !errors.Is(err, writeErr) {
		t.Fatalf("TriggerOnEnter with write failure = %v, want %v", err, writeErr)
	}

	// Once writes recover, retrying TriggerOnEnter for the same entry persists the failed obligation.
	failWrites.Store(false)
	testutil.FailErr(t, "retry TriggerOnEnter", h.Workflows.Manager.Obligations.TriggerOnEnter(ctx, curMid, committedEntryID, dir, def))
	afterVars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "read vars after obligation recovery", err)
	if !conditions.ObligationFailedInVars(afterVars, "fail_scan") {
		t.Fatalf("expected fail_scan obligation failure persisted in vars: %+v", afterVars)
	}
}

func testInitialEntryReadFailureAfterBookkeepingWriteRecoversOnce(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(true)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "initial-entry-read-failure")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	h.RegisterManifest(workflowdef.Manifest{
		ID: "initial-read-fail-flow", Version: "1.0.0", Name: "Initial Read Fail Flow",
		Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "Begin"},
		Phases:   []string{"start", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "start", ActivityLabel: "Start",
				OnEnter:      workflowdef.PhaseOnEnter{PromptCoordinator: true},
				CompleteWhen: "gates_satisfied",
				Gates:        []string{"start_done"},
				Next:         "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})

	readErr := errors.New("transient vars read failed")
	var failRead atomic.Bool
	origChildrenRuns := h.Workflows.Manager.Children.Runs
	h.Workflows.Manager.Children.Runs = &failingVarsRunsRepo{
		RunsRepository: origChildrenRuns,
		fail:           &failRead,
		err:            readErr,
	}
	defer func() { h.Workflows.Manager.Children.Runs = origChildrenRuns }()

	origEnter := h.Workflows.Manager.Phases.PhaseEnterHook
	var hooked atomic.Bool
	h.Workflows.Manager.Phases.PhaseEnterHook = func(hCtx context.Context, rc *workflowphases.RunContext, def workflowdef.PhaseDef) error {
		if origEnter != nil {
			if err := origEnter(hCtx, rc, def); err != nil {
				return err
			}
		}
		if rc != nil && rc.Phase == "start" && hooked.CompareAndSwap(false, true) {
			// Bookkeeping write moves revision 1 -> 2 while EntryID remains 1.
			updated, committed, sErr := h.Workflows.Manager.Vars.StampForPhaseEntry(hCtx, rc.RunID, 1, "start", func(_ context.Context, _ *api.WorkflowRun, v map[string]any) (map[string]any, bool, error) {
				return runstate.SetHostVar(v, "start.bookkeeping", "done"), true, nil
			})
			if sErr != nil {
				return sErr
			}
			if !committed || updated == nil || updated.Revision != 2 {
				return errors.New("expected bookkeeping write to commit revision 2")
			}
			// Fail the next vars read during ReconcileInitial before any wake can claim.
			failRead.Store(true)
		}
		return nil
	}
	defer func() { h.Workflows.Manager.Phases.PhaseEnterHook = origEnter }()

	seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	reqCountBefore := countCoordinatorRequests(h.Recording.AllRequests())

	_, startErr := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "initial-read-fail-flow", WorkflowVersion: "1.0.0", Request: "Begin",
	})
	if !errors.Is(startErr, readErr) {
		t.Fatalf("StartHuman err = %v, want %v", startErr, readErr)
	}
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	if wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore); len(wakes) != 0 {
		t.Fatalf("wakes during failed read = %+v, want 0", wakes)
	}
	if got := countCoordinatorRequests(h.Recording.AllRequests()) - reqCountBefore; got != 0 {
		t.Fatalf("coordinator requests during failed read = %d, want 0", got)
	}

	// Recovery after read heals must deliver EntryID=1 exactly once.
	failRead.Store(false)
	active, err := h.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sess.ID)
	testutil.FailErr(t, "active run after failed start read", err)
	if active == nil || active.Revision != 2 {
		t.Fatalf("active run = %+v, want revision 2", active)
	}
	_, err = h.Workflows.Manager.Children.ReconcileRun(ctx, active.ID)
	testutil.FailErr(t, "ReconcileRun recovery", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
	if len(wakes) != 1 || wakes[0].State != api.WakeStateDelivered || wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.PhaseID != "start" || wakes[0].PhaseEntryPrompt.EntryID != 1 {
		t.Fatalf("recovery wakes = %+v, want 1 delivered wake for start entry 1", wakes)
	}
	if got := countCoordinatorRequests(h.Recording.AllRequests()) - reqCountBefore; got != 1 {
		t.Fatalf("recovery coordinator requests = %d, want 1", got)
	}
}

func testPendingRequestAnswerEntryIdentityAndRealAdvance(t *testing.T) {
	// Part 1: Pending request answer establishes one committed entry before
	// entry effects, keeps that same EntryID across consecutive writes and
	// MarkRequestPhaseActive, and delivers the coordinator wake once for it.
	h := BuildForTest(t, WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(true)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "pending-request-entry-id")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	h.RegisterManifest(workflowdef.Manifest{
		ID: "pending-req-single-entry", Version: "1.0.0", Name: "Pending Request Single Entry",
		Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Question: "What should we build?"},
		Phases:   []string{"start", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "start", ActivityLabel: "Start",
				OnEnter:      workflowdef.PhaseOnEnter{PromptCoordinator: true},
				CompleteWhen: "gates_satisfied",
				Gates:        []string{"start_done"},
				Next:         "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})

	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "pending-req-single-entry", WorkflowVersion: "1.0.0",
	})
	testutil.FailErr(t, "StartHuman pending request", err)

	var seenEntryID atomic.Int64
	var secondWriteCommitted atomic.Bool
	origEnter := h.Workflows.Manager.Phases.PhaseEnterHook
	h.Workflows.Manager.Phases.PhaseEnterHook = func(hCtx context.Context, rc *workflowphases.RunContext, def workflowdef.PhaseDef) error {
		if origEnter != nil {
			if err := origEnter(hCtx, rc, def); err != nil {
				return err
			}
		}
		if rc != nil && rc.Phase == "start" {
			seenEntryID.Store(rc.EntryID)
			// Consecutive entry effects in the same deferred activation must both match rc.EntryID.
			_, c1, err := h.Workflows.Manager.Vars.StampForPhaseEntry(hCtx, rc.RunID, rc.EntryID, "start", func(_ context.Context, _ *api.WorkflowRun, v map[string]any) (map[string]any, bool, error) {
				return runstate.SetHostVar(v, "deferred.effect1", "ok"), true, nil
			})
			if err != nil || !c1 {
				return errors.New("first deferred entry effect did not commit")
			}
			_, c2, err := h.Workflows.Manager.Vars.StampForPhaseEntry(hCtx, rc.RunID, rc.EntryID, "start", func(_ context.Context, _ *api.WorkflowRun, v map[string]any) (map[string]any, bool, error) {
				return runstate.SetHostVar(v, "deferred.effect2", "ok"), true, nil
			})
			if err != nil {
				return err
			}
			secondWriteCommitted.Store(c2)
		}
		return nil
	}

	seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	reqCountBefore := countCoordinatorRequests(h.Recording.AllRequests())

	resolved, err := h.Workflows.Manager.Feedback.ResolveUserFeedback(ctx, sess.ID, run.ID, runstate.WorkflowRequestFeedbackID, "Build the widget")
	testutil.FailErr(t, "ResolveUserFeedback", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	h.Workflows.Manager.Phases.PhaseEnterHook = origEnter

	committedEntryID := seenEntryID.Load()
	if committedEntryID <= 0 || !secondWriteCommitted.Load() {
		t.Fatalf("deferred entry effects: seenEntryID=%d secondCommitted=%v", committedEntryID, secondWriteCommitted.Load())
	}
	resolvedVars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, resolved.ID)
	testutil.FailErr(t, "read resolved vars", err)
	if wake, ok := runstate.CommittedPhaseWakeFromVars(resolvedVars, resolved); !ok || wake.EntryID != committedEntryID || wake.Kind != runstate.PhaseWakeEntry {
		t.Fatalf("committed wake after MarkRequestPhaseActive = (%+v, %v), want EntryID=%d Kind=entry", wake, ok, committedEntryID)
	}
	wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
	if len(wakes) != 1 || wakes[0].State != api.WakeStateDelivered || wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.PhaseID != "start" || wakes[0].PhaseEntryPrompt.EntryID != committedEntryID {
		t.Fatalf("deferred request wakes = %+v, want 1 delivered wake for start entry %d", wakes, committedEntryID)
	}
	if got := countCoordinatorRequests(h.Recording.AllRequests()) - reqCountBefore; got != 1 {
		t.Fatalf("deferred request coordinator requests = %d, want 1", got)
	}

	// Part 2: When ReconcileInitial auto-advances out of the initial phase,
	// MarkRequestPhaseActive preserves the new phase's own committed EntryID.
	dir2 := h.ProjectDir(t, "pending-request-auto-advance")
	sess2, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir2)
	testutil.FailErr(t, "create second session", err)
	h.RegisterManifest(workflowdef.Manifest{
		ID: "pending-req-auto-advance", Version: "1.0.0", Name: "Pending Request Auto Advance",
		Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Question: "What next?"},
		Phases:   []string{"start", "execute", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "start", ActivityLabel: "Start", Next: "execute"},
			{
				ID: "execute", ActivityLabel: "Execute",
				OnEnter:      workflowdef.PhaseOnEnter{PromptCoordinator: true},
				CompleteWhen: "gates_satisfied",
				Gates:        []string{"exec_done"},
				Next:         "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})
	run2, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess2.ID, api.StartWorkflowRunRequest{
		WorkflowID: "pending-req-auto-advance", WorkflowVersion: "1.0.0",
	})
	testutil.FailErr(t, "StartHuman auto-advance pending request", err)

	seqBefore2 := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess2.ID).Wakes.Snapshot())
	reqCountBefore2 := countCoordinatorRequests(h.Recording.AllRequests())
	advanced, err := h.Workflows.Manager.Feedback.ResolveUserFeedback(ctx, sess2.ID, run2.ID, runstate.WorkflowRequestFeedbackID, "Run execute")
	testutil.FailErr(t, "ResolveUserFeedback auto-advance", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	if advanced.CurrentPhase != "execute" {
		t.Fatalf("advanced phase = %q, want execute", advanced.CurrentPhase)
	}
	advVars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, advanced.ID)
	testutil.FailErr(t, "read advanced vars", err)
	advWake, ok := runstate.CommittedPhaseWakeFromVars(advVars, advanced)
	if !ok || advWake.Phase != "execute" || advWake.EntryID <= 0 || advWake.EntryID == advanced.Revision {
		t.Fatalf("auto-advanced wake = (%+v, %v) at revision %d, want execute entry preserved from advance (not overwritten by MarkRequestPhaseActive)", advWake, ok, advanced.Revision)
	}
	wakes2 := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess2.ID).Wakes.Snapshot(), seqBefore2)
	if len(wakes2) != 1 || wakes2[0].State != api.WakeStateDelivered || wakes2[0].PhaseEntryPrompt == nil || wakes2[0].PhaseEntryPrompt.PhaseID != "execute" || wakes2[0].PhaseEntryPrompt.EntryID != advWake.EntryID {
		t.Fatalf("auto-advanced wakes = %+v, want 1 delivered wake for execute entry %d", wakes2, advWake.EntryID)
	}
	if got := countCoordinatorRequests(h.Recording.AllRequests()) - reqCountBefore2; got != 1 {
		t.Fatalf("auto-advanced coordinator requests = %d, want 1", got)
	}
}

func testPendingRequestSamePhaseAutoReentryDeliversOnce(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(true)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "pending-request-same-phase-reentry")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	loopKind := &stubObligationKind{name: "loop_ready"}
	loopKind.status.Store(api.ObligationStatusComplete)
	condDeps := conditionstest.Dependencies()
	condDeps.ObligationResolvers = map[string]conditions.ObligationStatusReader{"loop_ready": loopKind}
	condReg, err := conditions.NewDefaultRegistry(condDeps)
	testutil.FailErr(t, "conditions registry", err)
	h.Workflows.Manager.SetConditionRegistry(condReg)

	h.RegisterManifest(workflowdef.Manifest{
		ID: "pending-req-same-phase", Version: "1.0.0", Name: "Pending Request Same Phase",
		Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Question: "What to loop on?"},
		Phases:   []string{"work", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "work", ActivityLabel: "Work",
				OnReenter:    workflowdef.PhaseOnReenter{ReenterLeg: "same-phase-loop:{session_id}"},
				CompleteWhen: "gates_satisfied",
				Gates:        []string{workflowdef.ObligationGateLeaf("loop_ready")},
				Next:         "work",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})

	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "pending-req-same-phase", WorkflowVersion: "1.0.0",
	})
	testutil.FailErr(t, "StartHuman same-phase pending request", err)

	// Flip loop_ready back to pending on re-entry so ReconcileInitial takes
	// exactly one same-phase auto-advance, and verify re-entry delivers once.
	origReenter := h.Workflows.Manager.Phases.PhaseReenterHook
	var reenterEntryID atomic.Int64
	h.Workflows.Manager.Phases.PhaseReenterHook = func(hCtx context.Context, rc *workflowphases.RunContext, def workflowdef.PhaseDef) {
		if origReenter != nil {
			origReenter(hCtx, rc, def)
		}
		if rc != nil && rc.RunID == run.ID && rc.Phase == "work" {
			reenterEntryID.Store(rc.EntryID)
			loopKind.status.Store(api.ObligationStatusPending)
		}
	}
	defer func() { h.Workflows.Manager.Phases.PhaseReenterHook = origReenter }()

	seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	reqCountBefore := countCoordinatorRequests(h.Recording.AllRequests())

	resolved, err := h.Workflows.Manager.Feedback.ResolveUserFeedback(ctx, sess.ID, run.ID, runstate.WorkflowRequestFeedbackID, "Run the loop")
	testutil.FailErr(t, "ResolveUserFeedback same-phase", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	if resolved.CurrentPhase != "work" {
		t.Fatalf("resolved phase = %q, want work", resolved.CurrentPhase)
	}
	vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, resolved.ID)
	testutil.FailErr(t, "read same-phase vars", err)
	wake, ok := runstate.CommittedPhaseWakeFromVars(vars, resolved)
	if !ok || wake.Phase != "work" || wake.Kind != runstate.PhaseWakeReenter || wake.EntryID != reenterEntryID.Load() || wake.EntryID == resolved.Revision {
		t.Fatalf("same-phase committed wake = (%+v, %v) reenterEntryID=%d revision=%d, want reenter with post-advance EntryID preserved across MarkRequestPhaseActive", wake, ok, reenterEntryID.Load(), resolved.Revision)
	}
	wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
	delivered := 0
	for _, w := range wakes {
		if w.State == api.WakeStateDelivered {
			delivered++
		}
	}
	if delivered != 1 {
		t.Fatalf("same-phase reentry delivered wakes = %d (all=%+v), want 1", delivered, wakes)
	}
	if got := countCoordinatorRequests(h.Recording.AllRequests()) - reqCountBefore; got != 1 {
		t.Fatalf("same-phase reentry coordinator requests = %d, want 1", got)
	}
}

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

		before := countCoordinatorRequests(h.Recording.AllRequests())
		testutil.FailErr(t, "RecoverOpenRuns boot 1", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

		got := countCoordinatorRequests(h.Recording.AllRequests()) - before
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

		before := countCoordinatorRequests(h.Recording.AllRequests())
		testutil.FailErr(t, "RecoverOpenRuns boot 2", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

		got := countCoordinatorRequests(h.Recording.AllRequests()) - before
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
		if after := countCoordinatorRequests(h.Recording.AllRequests()) - before; after != 0 {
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

		before := countCoordinatorRequests(h.Recording.AllRequests())
		testutil.FailErr(t, "RecoverOpenRuns after host interruption", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		if got := countCoordinatorRequests(h.Recording.AllRequests()) - before; got != 1 {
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

		before := countCoordinatorRequests(h.Recording.AllRequests())
		testutil.FailErr(t, "RecoverOpenRuns after ack failure", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		if got := countCoordinatorRequests(h.Recording.AllRequests()) - before; got != 0 {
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

			before := countCoordinatorRequests(h.Recording.AllRequests())
			testutil.FailErr(t, "RecoverOpenRuns", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
			h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
			if got := countCoordinatorRequests(h.Recording.AllRequests()) - before; got != 0 {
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
	pendingOb := &stubObligationKind{name: "survey_scan"}
	pendingOb.status.Store(api.ObligationStatusPending)
	h.Workflows.Manager.Obligations.Register(pendingOb)
	condDeps := conditionstest.Dependencies()
	condDeps.ObligationResolvers = map[string]conditions.ObligationStatusReader{"survey_scan": pendingOb}
	condReg, err := conditions.NewDefaultRegistry(condDeps)
	testutil.FailErr(t, "conditions registry", err)
	h.Workflows.Manager.SetConditionRegistry(condReg)
	h.RegisterManifest(workflowdef.Manifest{
		ID:       "host-hold-start",
		Version:  "1.0.0",
		Name:     "Host Hold Start",
		Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "go"},
		Phases:   []string{"ingest", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "ingest",
				ActivityLabel: "Ingest",
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{workflowdef.ObligationGateLeaf("survey_scan")},
				OnEnter: workflowdef.PhaseOnEnter{
					PromptCoordinator: true,
					Obligations:       []workflowdef.ObligationDef{{Kind: "survey_scan"}},
				},
				Next: "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})

	// Attach a preceding turn before StartHuman, and attach an intervening turn
	// between capture and parking inside OnPhaseEnter: start must cancel ONLY t1Ctx.
	t1Ctx := h.Sessions.Manager.Runner.Execution.Attach(ctx, sess.ID)
	var t2Ctx context.Context
	pendingOb.onEnterHook = func() {
		if t2Ctx == nil {
			t2Ctx = h.Sessions.Manager.Runner.Execution.Attach(ctx, sess.ID)
		}
	}

	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "host-hold-start", WorkflowVersion: "1.0.0", Request: "go",
	})
	testutil.FailErr(t, "StartHuman", err)
	if !errors.Is(context.Cause(t1Ctx), context.Canceled) {
		t.Fatalf("preceding turn cause = %v (err=%v), want context.Canceled", context.Cause(t1Ctx), t1Ctx.Err())
	}
	if t2Ctx == nil {
		t.Fatal("intervening turn was not attached between capture and parking")
	}
	if t2Ctx.Err() != nil {
		t.Fatalf("intervening turn attached between capture and park was canceled: %v (cause=%v)", t2Ctx.Err(), context.Cause(t2Ctx))
	}

	// Reconcile while parked: must NOT cancel the intervening turn.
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
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{WorkflowID: "child-quick", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone},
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

		before := countCoordinatorRequests(h.Recording.AllRequests())
		testutil.FailErr(t, "RecoverOpenRuns boot 1", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		if got := countCoordinatorRequests(h.Recording.AllRequests()) - before; got != 1 {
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

		before := countCoordinatorRequests(h.Recording.AllRequests())
		testutil.FailErr(t, "RecoverOpenRuns boot 2", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		if got := countCoordinatorRequests(h.Recording.AllRequests()) - before; got != 0 {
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

		pendingOb := &stubObligationKind{name: "survey_scan"}
		pendingOb.status.Store(api.ObligationStatusPending)
		h.Workflows.Manager.Obligations.Register(pendingOb)
		condDeps := conditionstest.Dependencies()
		condDeps.ObligationResolvers = map[string]conditions.ObligationStatusReader{"survey_scan": pendingOb}
		condReg, err := conditions.NewDefaultRegistry(condDeps)
		testutil.FailErr(t, "conditions registry", err)
		h.Workflows.Manager.SetConditionRegistry(condReg)
		h.RegisterManifest(workflowdef.Manifest{
			ID:       "orphan-ob-flow",
			Version:  "1.0.0",
			Name:     "Orphan Obligation Flow",
			Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "go"},
			Phases:   []string{"ingest", "done"},
			Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
			PhaseDefs: []workflowdef.PhaseDef{
				{
					ID:            "ingest",
					ActivityLabel: "Ingest",
					CompleteWhen:  "gates_satisfied",
					Gates:         []string{workflowdef.ObligationGateLeaf("survey_scan")},
					OnEnter: workflowdef.PhaseOnEnter{
						Obligations: []workflowdef.ObligationDef{{Kind: "survey_scan"}},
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
		pendingOb.status.Store(api.ObligationStatusComplete)
		testutil.FailErr(t, "ReconcileOrphanedRuns abandoned", h.Workflows.Manager.Recovery.ReconcileOrphanedRuns(ctx, sess.ID))
		abandoned, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "get abandoned run", err)
		if abandoned.Status != api.WorkflowRunStatusInterrupted {
			t.Fatalf("abandoned run status = %s, want interrupted", abandoned.Status)
		}
	})
}

func TestAppWiringHonorsHostTurnBlockerInRecovery(t *testing.T) {
	h, _, sess, _ := setupClaimedRevisionFlow(t, "host-turn-blocker-wiring")
	ctx := h.OwnerCtx(t, t.Context())

	if h.Workflows.Manager.Children.HostTurnBlocked == nil {
		t.Fatal("app wiring did not connect Children.HostTurnBlocked")
	}
	blocked, err := h.Workflows.Manager.Children.HostTurnBlocked(ctx, sess.ID)
	testutil.FailErr(t, "HostTurnBlocked before failure", err)
	if blocked {
		t.Fatal("expected HostTurnBlocked=false before turn failure")
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = h.DB.ExecContext(ctx, `
		INSERT INTO turns (id, session_id, project_id, origin, status, input_json, created_at, updated_at, progressed_at)
		VALUES ('turn-failed-blocker', ?, ?, 'user', 'failed', '{}', ?, ?, ?)`,
		sess.ID, sess.ProjectID, now, now, now)
	testutil.FailErr(t, "seed failed turn blocker", err)
	_, err = h.DB.ExecContext(ctx, `
		INSERT INTO session_turn_heads (session_id, turn_id) VALUES (?, 'turn-failed-blocker')
		ON CONFLICT (session_id) DO UPDATE SET turn_id = excluded.turn_id`, sess.ID)
	testutil.FailErr(t, "make the failed turn the session's head", err)

	blocked, err = h.Workflows.Manager.Children.HostTurnBlocked(ctx, sess.ID)
	testutil.FailErr(t, "HostTurnBlocked after failed turn", err)
	if !blocked {
		t.Fatal("app-wired Children.HostTurnBlocked did not report failed turn blocker")
	}
}
