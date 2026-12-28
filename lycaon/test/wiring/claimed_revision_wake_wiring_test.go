package wiring

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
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
	if wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.PhaseID != "final" || wakes[0].PhaseEntryPrompt.Revision != finalRun.Revision {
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
	if wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.PhaseID != "final" || wakes[0].PhaseEntryPrompt.Revision != finalRun.Revision {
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
	if wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.PhaseID != "final" || wakes[0].PhaseEntryPrompt.Revision != finalRun.Revision {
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
	if len(wakes) != 1 || wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.PhaseID != "final" || wakes[0].PhaseEntryPrompt.Revision != finalRun.Revision {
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
	if len(wakes) != 1 || wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.PhaseID != "review" || wakes[0].PhaseEntryPrompt.Revision != reentered.Revision {
		t.Fatalf("wakes = %+v, want 1 wake for reentered review revision %d", wakes, reentered.Revision)
	}
	if got := countCoordinatorRequests(h.Recording.AllRequests()); got != reqCountAfterReentered {
		t.Fatalf("stale review entry triggered %d extra coordinator LLM requests, want 0", got-reqCountAfterReentered)
	}
}
