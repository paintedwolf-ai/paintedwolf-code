package workflow

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func countChildrenByParent(t *testing.T, wfStore *runstate.Repository, sessionID, parentID string) int {
	t.Helper()
	runs, err := wfStore.Runs.ListBySession(t.Context(), sessionID, 100, nil)
	testutil.FailErr(t, "list session runs", err)
	count := 0
	for i := range runs {
		if runs[i].ParentRunID != nil && *runs[i].ParentRunID == parentID {
			count++
		}
	}
	return count
}

type barrierStartChild struct {
	runstate.StartsRepository
	held    atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (b *barrierStartChild) StartChild(ctx context.Context, parent, child *api.WorkflowRun, mutation runstate.ChildStartMutation) error {
	if b.held.CompareAndSwap(false, true) {
		close(b.entered)
		<-b.release
	}
	return b.StartsRepository.StartChild(ctx, parent, child, mutation)
}

func TestDelayedChildASettlementDoesNotDisturbPhaseBChild(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:       "parent-ab-delayed-settle",
		Version:  "1.0.0",
		Name:     "Parent AB Delayed Settle",
		Phases:   []string{"phase_a", "phase_b", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "phase_a",
				ActivityLabel: "Phase A",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "phase_b",
			},
			{
				ID:            "phase_b",
				ActivityLabel: "Phase B",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-y", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"), simpleChildManifest("child-y"))

	var mu sync.Mutex
	var completedIDs []string
	f.mgr.Children.OnRunCompleted = func(_ context.Context, run *api.WorkflowRun) {
		mu.Lock()
		completedIDs = append(completedIDs, run.ID)
		mu.Unlock()
	}

	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "parent-ab-delayed-settle", WorkflowVersion: "1.0.0", Request: "ab delayed",
	})
	testutil.FailErr(t, "start parent", err)

	childA, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get child A", err)
	if childA == nil {
		t.Fatal("expected phase_a child run")
	}

	// Hold a delayed ReconcileTerminalRun(childA) callback until phase_b has started childB.
	delayedEntered := make(chan struct{})
	releaseDelayed := make(chan struct{})
	delayedDone := make(chan error, 1)
	var phaseBHookOnce sync.Once
	f.mgr.Phases.PhaseEnterHook = func(_ context.Context, rc *workflowphases.RunContext, _ workflowdef.PhaseDef) error {
		if rc.RunID == parent.ID && rc.Phase == "phase_b" {
			phaseBHookOnce.Do(func() {
				staleChildA, loadErr := f.wfStore.Runs.Get(ctx, childA.ID)
				if loadErr != nil {
					delayedDone <- loadErr
					close(delayedEntered)
					return
				}
				go func() {
					close(delayedEntered)
					<-releaseDelayed
					_, err := f.mgr.Children.ReconcileRun(ctx, staleChildA.ID)
					delayedDone <- err
				}()
				<-delayedEntered
			})
		}
		return nil
	}

	// Complete child A -> parent moves to phase_b and starts child B while the
	// delayed child A reconciliation is still held.
	_, err = f.mgr.Phases.Advance(ctx, childA.ID)
	testutil.FailErr(t, "complete child A", err)

	childB, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get child B", err)
	if childB == nil || childB.ID == childA.ID {
		t.Fatalf("expected distinct phase_b child run, got %+v", childB)
	}

	// Release the delayed ReconcileRun(childA) while parent waits on child B.
	close(releaseDelayed)
	testutil.FailErr(t, "delayed ReconcileRun(childA)", <-delayedDone)

	// Reconciling parent directly while child B runs must also leave parent paused on child B.
	_, err = f.mgr.Children.ReconcileRun(ctx, parent.ID)
	testutil.FailErr(t, "ReconcileRun(parent) while child B runs", err)

	// Parent must remain paused_on_child in phase_b bound to child B.
	gotParent, err := f.wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload parent", err)
	if gotParent.CurrentPhase != "phase_b" || gotParent.Status != api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("parent after stale child A settlement = (%q, %q), want (phase_b, paused_on_child)", gotParent.CurrentPhase, gotParent.Status)
	}
	vars, err := f.wfStore.Runs.GetScaffoldVars(ctx, parent.ID)
	testutil.FailErr(t, "get parent vars", err)
	if bound := ChildRunIDFromVars(vars); bound != childB.ID {
		t.Fatalf("parent child_run.id = %q, want %q", bound, childB.ID)
	}
	if status, _ := runstate.DotPathString(vars, "child_run.status"); status != "" {
		t.Fatalf("parent child_run.status = %q, want empty while child B runs", status)
	}
	if count := countChildrenByParent(t, f.wfStore, f.sess.ID, parent.ID); count != 2 {
		t.Fatalf("child count = %d, want 2", count)
	}

	// Child A's own completion was announced once (idempotent on replay).
	mu.Lock()
	childAAnnouncements := 0
	for _, id := range completedIDs {
		if id == childA.ID {
			childAAnnouncements++
		}
	}
	mu.Unlock()
	if childAAnnouncements != 1 {
		t.Fatalf("child A OnRunCompleted count = %d, want 1", childAAnnouncements)
	}

	// Completing child B finishes the parent cleanly.
	_, err = f.mgr.Phases.Advance(ctx, childB.ID)
	testutil.FailErr(t, "complete child B", err)
	finalParent, err := f.wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload final parent", err)
	if finalParent.CurrentPhase != "done" || finalParent.Status != api.WorkflowRunStatusComplete {
		t.Fatalf("final parent = (%q, %q), want (done, complete)", finalParent.CurrentPhase, finalParent.Status)
	}
	if count := countChildrenByParent(t, f.wfStore, f.sess.ID, parent.ID); count != 2 {
		t.Fatalf("final child count = %d, want 2", count)
	}
}

func TestInvokeOnPhaseEnterRaceWhenAutoAdvanceAlreadyFinishedChild(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:       "parent-enter-race-finished",
		Version:  "1.0.0",
		Name:     "Parent Enter Race Finished",
		Phases:   []string{"phase_a", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "phase_a",
				ActivityLabel: "Phase A",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "var_truthy:ready",
				Gates:         []string{"child_run_complete"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))

	hookEntered := make(chan string, 1)
	releaseHook := make(chan struct{})
	var hookOnce sync.Once
	f.mgr.Phases.PhaseEnterHook = func(_ context.Context, rc *workflowphases.RunContext, _ workflowdef.PhaseDef) error {
		if rc.WorkflowID == "parent-enter-race-finished" && rc.Phase == "phase_a" {
			hookOnce.Do(func() {
				hookEntered <- rc.RunID
				<-releaseHook
			})
		}
		return nil
	}

	startDone := make(chan error, 1)
	go func() {
		_, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "parent-enter-race-finished", WorkflowVersion: "1.0.0", Request: "enter race",
		})
		startDone <- err
	}()

	parentID := <-hookEntered

	// Before the initial InvokeOnPhaseEnter runs, auto-advance starts child-x and child-x completes.
	_, err := f.mgr.Phases.TryAutoAdvance(ctx, parentID)
	testutil.FailErr(t, "TryAutoAdvance starts child", err)
	child1, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parentID)
	testutil.FailErr(t, "get child1", err)
	if child1 == nil {
		t.Fatal("expected TryAutoAdvance to start child1")
	}
	_, err = f.mgr.Phases.Advance(ctx, child1.ID)
	testutil.FailErr(t, "complete child1", err)

	// Now release StartHuman so its delayed InvokeOnPhaseEnter runs.
	close(releaseHook)
	testutil.FailErr(t, "StartHuman after child already finished", <-startDone)

	if count := countChildrenByParent(t, f.wfStore, f.sess.ID, parentID); count != 1 {
		t.Fatalf("child count = %d, want 1 (must not start duplicate child)", count)
	}
	parent, err := f.wfStore.Runs.Get(ctx, parentID)
	testutil.FailErr(t, "reload parent", err)
	if parent.CurrentPhase != "phase_a" || parent.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("parent = (%q, %q), want (phase_a, running)", parent.CurrentPhase, parent.Status)
	}
	vars, err := f.wfStore.Runs.GetScaffoldVars(ctx, parentID)
	testutil.FailErr(t, "get parent vars", err)
	if bound := ChildRunIDFromVars(vars); bound != child1.ID {
		t.Fatalf("child_run.id = %q, want %q", bound, child1.ID)
	}
	if status, _ := runstate.DotPathString(vars, "child_run.status"); status != string(api.WorkflowRunStatusComplete) {
		t.Fatalf("child_run.status = %q, want complete", status)
	}
}

func TestInvokeOnPhaseEnterRaceWhenParentAlreadyMovedToNextPhase(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:       "parent-enter-race-moved",
		Version:  "1.0.0",
		Name:     "Parent Enter Race Moved",
		Phases:   []string{"phase_a", "phase_b", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "phase_a",
				ActivityLabel: "Phase A",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Transitions: []workflowdef.PhaseTransitionDef{{
					ID: "skip_to_b", Label: "Skip", To: "phase_b", Actors: []string{workflowdef.TransitionActorHuman},
				}},
				Next: "phase_b",
			},
			{
				ID:            "phase_b",
				ActivityLabel: "Phase B",
				CompleteWhen:  "var_truthy:b_done",
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))

	hookEntered := make(chan string, 1)
	releaseHook := make(chan struct{})
	var hookOnce sync.Once
	f.mgr.Phases.PhaseEnterHook = func(_ context.Context, rc *workflowphases.RunContext, _ workflowdef.PhaseDef) error {
		if rc.WorkflowID == "parent-enter-race-moved" && rc.Phase == "phase_a" {
			hookOnce.Do(func() {
				hookEntered <- rc.RunID
				<-releaseHook
			})
		}
		return nil
	}

	startDone := make(chan error, 1)
	go func() {
		_, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "parent-enter-race-moved", WorkflowVersion: "1.0.0", Request: "moved race",
		})
		startDone <- err
	}()

	parentID := <-hookEntered

	// Move parent to phase_b before phase_a's InvokeOnPhaseEnter runs.
	_, err := f.mgr.Phases.FireTransition(ctx, parentID, "skip_to_b", workflowdef.TransitionActorHuman)
	testutil.FailErr(t, "transition to phase_b", err)

	close(releaseHook)
	testutil.FailErr(t, "StartHuman after parent moved to phase_b", <-startDone)

	if count := countChildrenByParent(t, f.wfStore, f.sess.ID, parentID); count != 0 {
		t.Fatalf("child count = %d, want 0 (must not start phase_a child in phase_b)", count)
	}
	parent, err := f.wfStore.Runs.Get(ctx, parentID)
	testutil.FailErr(t, "reload parent", err)
	if parent.CurrentPhase != "phase_b" || parent.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("parent = (%q, %q), want (phase_b, running)", parent.CurrentPhase, parent.Status)
	}
	vars, err := f.wfStore.Runs.GetScaffoldVars(ctx, parentID)
	testutil.FailErr(t, "get parent vars", err)
	if bound := ChildRunIDFromVars(vars); bound != "" {
		t.Fatalf("child_run.id = %q, want empty", bound)
	}
}

func TestInvokeOnPhaseEnterConcurrentStartChildRevisionConflictSettlesCleanly(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:       "parent-enter-race-commit",
		Version:  "1.0.0",
		Name:     "Parent Enter Race Commit",
		Phases:   []string{"phase_a", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "phase_a",
				ActivityLabel: "Phase A",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))

	barrier := &barrierStartChild{
		StartsRepository: f.mgr.Children.Starts,
		entered:          make(chan struct{}),
		release:          make(chan struct{}),
	}
	f.mgr.Children.Starts = barrier

	startDone := make(chan *api.WorkflowRun, 1)
	startErr := make(chan error, 1)
	go func() {
		run, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "parent-enter-race-commit", WorkflowVersion: "1.0.0", Request: "commit race",
		})
		startDone <- run
		startErr <- err
	}()

	// Wait until StartHuman has read parent+vars and is about to call StartChild.
	<-barrier.entered

	active, err := f.wfStore.Runs.ActiveBySession(ctx, f.sess.ID)
	testutil.FailErr(t, "find active parent", err)
	if active == nil {
		t.Fatal("expected active parent run")
	}

	// Concurrent TryAutoAdvance starts the child first, advancing parent revision.
	_, err = f.mgr.Phases.TryAutoAdvance(ctx, active.ID)
	testutil.FailErr(t, "TryAutoAdvance wins StartChild", err)

	// Release the first goroutine; its StartChild hits ErrRevisionConflict and settles cleanly.
	close(barrier.release)
	testutil.FailErr(t, "StartHuman settles revision conflict", <-startErr)
	<-startDone

	child, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, active.ID)
	testutil.FailErr(t, "get winning child", err)
	if child == nil {
		t.Fatal("expected one child run")
	}
	if count := countChildrenByParent(t, f.wfStore, f.sess.ID, active.ID); count != 1 {
		t.Fatalf("child count = %d, want 1", count)
	}
	parent, err := f.wfStore.Runs.Get(ctx, active.ID)
	testutil.FailErr(t, "reload parent", err)
	if parent.CurrentPhase != "phase_a" || parent.Status != api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("parent = (%q, %q), want (phase_a, paused_on_child)", parent.CurrentPhase, parent.Status)
	}
	vars, err := f.wfStore.Runs.GetScaffoldVars(ctx, active.ID)
	testutil.FailErr(t, "get parent vars", err)
	if bound := ChildRunIDFromVars(vars); bound != child.ID {
		t.Fatalf("child_run.id = %q, want %q", bound, child.ID)
	}
}

func TestChildLifecyclePlainCases(t *testing.T) {
	t.Run("ends_normally", func(t *testing.T) {
		ctx := t.Context()
		parentManifest := workflowdef.Manifest{
			ID:       "parent-plain-normal",
			Version:  "1.0.0",
			Name:     "Parent Plain Normal",
			Phases:   []string{"execute", "done"},
			Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
			PhaseDefs: []workflowdef.PhaseDef{
				{
					ID:            "execute",
					ActivityLabel: "Execute",
					InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
						WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
					},
					InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
					CompleteWhen:  "gates_satisfied",
					Gates:         []string{"child_run_complete"},
					Next:          "done",
				},
				{ID: "done", ActivityLabel: "Done", Terminal: true},
			},
		}
		f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))
		var completed []string
		f.mgr.Children.OnRunCompleted = func(_ context.Context, run *api.WorkflowRun) {
			completed = append(completed, run.ID)
		}

		parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "parent-plain-normal", WorkflowVersion: "1.0.0", Request: "normal",
		})
		testutil.FailErr(t, "start parent", err)
		child, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
		testutil.FailErr(t, "get child", err)
		_, err = f.mgr.Phases.Advance(ctx, child.ID)
		testutil.FailErr(t, "complete child", err)

		got, err := f.wfStore.Runs.Get(ctx, parent.ID)
		testutil.FailErr(t, "reload parent", err)
		if got.CurrentPhase != "done" || got.Status != api.WorkflowRunStatusComplete {
			t.Fatalf("parent = (%q, %q), want (done, complete)", got.CurrentPhase, got.Status)
		}
		if count := countChildrenByParent(t, f.wfStore, f.sess.ID, parent.ID); count != 1 {
			t.Fatalf("child count = %d, want 1", count)
		}
		if !slices.Contains(completed, child.ID) {
			t.Fatalf("completed announcements = %v, want child %q", completed, child.ID)
		}
	})

	t.Run("canceled", func(t *testing.T) {
		ctx := t.Context()
		parentManifest := workflowdef.Manifest{
			ID:       "parent-plain-cancel",
			Version:  "1.0.0",
			Name:     "Parent Plain Cancel",
			Phases:   []string{"execute", "done"},
			Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
			PhaseDefs: []workflowdef.PhaseDef{
				{
					ID:            "execute",
					ActivityLabel: "Execute",
					InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
						WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
					},
					InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
					CompleteWhen:  "gates_satisfied",
					Gates:         []string{"child_run_complete"},
					Next:          "done",
				},
				{ID: "done", ActivityLabel: "Done", Terminal: true},
			},
		}
		f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))

		parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "parent-plain-cancel", WorkflowVersion: "1.0.0", Request: "cancel",
		})
		testutil.FailErr(t, "start parent", err)
		child, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
		testutil.FailErr(t, "get child", err)
		_, err = f.mgr.Controls.Cancel(ctx, child.ID, "user canceled")
		testutil.FailErr(t, "cancel child", err)

		got, err := f.wfStore.Runs.Get(ctx, parent.ID)
		testutil.FailErr(t, "reload parent", err)
		if got.CurrentPhase != "execute" || got.Status != api.WorkflowRunStatusRunning {
			t.Fatalf("parent = (%q, %q), want (execute, running)", got.CurrentPhase, got.Status)
		}
		vars, err := f.wfStore.Runs.GetScaffoldVars(ctx, parent.ID)
		testutil.FailErr(t, "get parent vars", err)
		if bound := ChildRunIDFromVars(vars); bound != child.ID {
			t.Fatalf("child_run.id = %q, want %q", bound, child.ID)
		}
		if status, _ := runstate.DotPathString(vars, "child_run.status"); status != string(api.WorkflowRunStatusCanceled) {
			t.Fatalf("child_run.status = %q, want canceled", status)
		}
		if count := countChildrenByParent(t, f.wfStore, f.sess.ID, parent.ID); count != 1 {
			t.Fatalf("child count = %d, want 1", count)
		}
	})

	t.Run("ends_immediately_in_first_phase", func(t *testing.T) {
		ctx := t.Context()
		parentManifest := workflowdef.Manifest{
			ID:       "parent-plain-immediate",
			Version:  "1.0.0",
			Name:     "Parent Plain Immediate",
			Phases:   []string{"execute", "done"},
			Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
			PhaseDefs: []workflowdef.PhaseDef{
				{
					ID:            "execute",
					ActivityLabel: "Execute",
					InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
						WorkflowID: "child-immediate", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
					},
					InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
					CompleteWhen:  "gates_satisfied",
					Gates:         []string{"child_run_complete"},
					Next:          "done",
				},
				{ID: "done", ActivityLabel: "Done", Terminal: true},
			},
		}
		immediateChild := workflowdef.Manifest{
			ID:      "child-immediate",
			Version: "1.0.0",
			Name:    "Child Immediate",
			Phases:  []string{"done"},
			PhaseDefs: []workflowdef.PhaseDef{
				{ID: "done", ActivityLabel: "Done", Terminal: true},
			},
		}
		f := newChildBindingFixture(t, parentManifest, immediateChild)
		var completed []string
		f.mgr.Children.OnRunCompleted = func(_ context.Context, run *api.WorkflowRun) {
			completed = append(completed, run.ID)
		}

		parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "parent-plain-immediate", WorkflowVersion: "1.0.0", Request: "immediate",
		})
		testutil.FailErr(t, "start parent", err)

		got, err := f.wfStore.Runs.Get(ctx, parent.ID)
		testutil.FailErr(t, "reload parent", err)
		if got.CurrentPhase != "done" || got.Status != api.WorkflowRunStatusComplete {
			t.Fatalf("parent = (%q, %q), want (done, complete)", got.CurrentPhase, got.Status)
		}
		child, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
		testutil.FailErr(t, "get immediate child", err)
		if child == nil || child.Status != api.WorkflowRunStatusComplete {
			t.Fatalf("immediate child = %+v, want complete", child)
		}
		if count := countChildrenByParent(t, f.wfStore, f.sess.ID, parent.ID); count != 1 {
			t.Fatalf("child count = %d, want 1", count)
		}
		if !slices.Contains(completed, child.ID) {
			t.Fatalf("completed announcements = %v, want child %q", completed, child.ID)
		}
	})
}

func TestChildBFailsThenChildALateSuccessDoesNotCountForB(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:       "parent-ab-fail-b-late-a",
		Version:  "1.0.0",
		Name:     "Parent AB Fail B Late A",
		Phases:   []string{"phase_a", "phase_b", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "phase_a",
				ActivityLabel: "Phase A",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "phase_b",
			},
			{
				ID:            "phase_b",
				ActivityLabel: "Phase B",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-y", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"), simpleChildManifest("child-y"))

	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "parent-ab-fail-b-late-a", WorkflowVersion: "1.0.0", Request: "fail b late a",
	})
	testutil.FailErr(t, "start parent", err)

	childA, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get child A", err)
	_, err = f.mgr.Phases.Advance(ctx, childA.ID)
	testutil.FailErr(t, "complete child A", err)

	childB, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get child B", err)
	if childB == nil || childB.ID == childA.ID {
		t.Fatalf("expected child B in phase_b, got %+v", childB)
	}

	// Child B fails -> parent returns to running in phase_b bound to child B with failed status.
	_, err = f.mgr.Controls.Fail(ctx, childB.ID, api.WorkflowFailure{Code: "boom", Message: "child B failed"})
	testutil.FailErr(t, "fail child B", err)

	// Late settlement for child A arrives; it must not overwrite child B's failed status or advance parent.
	_, err = f.mgr.Children.ReconcileRun(ctx, childA.ID)
	testutil.FailErr(t, "late ReconcileRun(childA)", err)

	gotParent, err := f.wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload parent", err)
	if gotParent.CurrentPhase != "phase_b" || gotParent.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("parent = (%q, %q), want (phase_b, running)", gotParent.CurrentPhase, gotParent.Status)
	}
	vars, err := f.wfStore.Runs.GetScaffoldVars(ctx, parent.ID)
	testutil.FailErr(t, "get parent vars", err)
	if bound := ChildRunIDFromVars(vars); bound != childB.ID {
		t.Fatalf("child_run.id = %q, want %q", bound, childB.ID)
	}
	if status, _ := runstate.DotPathString(vars, "child_run.status"); status != string(api.WorkflowRunStatusFailed) {
		t.Fatalf("child_run.status = %q, want failed", status)
	}
}

func TestReconcileRunFailingWorkStartHoldsRunAndRecoversWithSingleNudge(t *testing.T) {
	ctx := t.Context()
	manifest := workflowdef.Manifest{
		ID:       "parent-work-start-hold",
		Version:  "1.0.0",
		Name:     "Parent Work Start Hold",
		Phases:   []string{"work", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", ActivityLabel: "Work", CompleteWhen: "var_truthy:done_flag", Next: "done"},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, manifest)

	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "work start hold",
	})
	testutil.FailErr(t, "start parent", err)

	// Simulate app startup where EnsurePhaseWork (e.g. topology start read) fails once.
	var failWork atomic.Bool
	failWork.Store(true)
	nudges := 0
	f.mgr.Children.EnsurePhaseWork = func(_ context.Context, _ *api.WorkflowRun, nudge bool) error {
		if failWork.Swap(false) {
			return errors.New("transient topology read failure")
		}
		if nudge {
			nudges++
		}
		return nil
	}

	testutil.FailErr(t, "RecoverOpenRuns holds run on work-start failure", f.mgr.Children.RecoverOpenRuns(ctx))
	held, err := f.wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload held run", err)
	if held.Status != api.WorkflowRunStatusPaused || held.PauseReason != PauseReasonRecoveryHeld {
		t.Fatalf("held run = (%q, %q), want (paused, %q)", held.Status, held.PauseReason, PauseReasonRecoveryHeld)
	}
	if nudges != 0 {
		t.Fatalf("nudges after failed work start = %d, want 0", nudges)
	}

	// Resuming after the transient failure resolves wakes the coordinator exactly once.
	resumed, err := f.mgr.Controls.Resume(ctx, parent.ID)
	testutil.FailErr(t, "Resume held run", err)
	if resumed.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("resumed status = %q, want running", resumed.Status)
	}
	if nudges != 1 {
		t.Fatalf("nudges after resume = %d, want 1", nudges)
	}

	// Calling ReconcileRun or Resume again does not nudge a second time.
	_, err = f.mgr.Children.ReconcileRun(ctx, parent.ID)
	testutil.FailErr(t, "second ReconcileRun", err)
	_, err = f.mgr.Controls.Resume(ctx, parent.ID)
	testutil.FailErr(t, "second Resume", err)
	if nudges != 1 {
		t.Fatalf("nudges after repeated reconcile/resume = %d, want 1", nudges)
	}
}

type recordingWorkerStop struct {
	mu               sync.Mutex
	canceled         []string
	heldReports      []string
	failNextHoldRead bool
	holdReadErr      error
}

func (r *recordingWorkerStop) CancelWorkersByRunID(_ context.Context, runID, _ string) error {
	r.mu.Lock()
	r.canceled = append(r.canceled, runID)
	r.mu.Unlock()
	return nil
}

func (r *recordingWorkerStop) SettleWorkerCancellationsByRunID(context.Context, string, string) error {
	return nil
}

func (r *recordingWorkerStop) ReportWorkersHeldByPause(_ context.Context, runID, occurrenceID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failNextHoldRead {
		r.failNextHoldRead = false
		return r.holdReadErr
	}
	r.heldReports = append(r.heldReports, runID+":"+occurrenceID)
	return nil
}

func (r *recordingWorkerStop) WithdrawPlannedWorkersByRunID(context.Context, string) error {
	return nil
}

func TestReconcilePausedRunReportsHeldWorkersAcrossFailureStartupLateHoldAndResume(t *testing.T) {
	manifest := workflowdef.Manifest{
		ID:       "parent-pause-hold-report",
		Version:  "1.0.0",
		Name:     "Parent Pause Hold Report",
		Phases:   []string{"work", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", ActivityLabel: "Work", CompleteWhen: "var_truthy:done_flag", Next: "done"},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}

	t.Run("read_fails_once_then_retry_pause_reports", func(t *testing.T) {
		ctx := t.Context()
		f := newChildBindingFixture(t, manifest)
		workerStop := &recordingWorkerStop{failNextHoldRead: true, holdReadErr: errors.New("transient worker read error")}
		f.mgr.Controls.Cleanup.Workers = workerStop

		run, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "pause read fail",
		})
		testutil.FailErr(t, "start run", err)
		paused, err := f.mgr.Controls.Pause(ctx, run.ID, "operator pause")
		testutil.FailErr(t, "first Pause", err)
		if paused.Status != api.WorkflowRunStatusPaused {
			t.Fatalf("status = %q, want paused", paused.Status)
		}
		if len(workerStop.heldReports) != 0 {
			t.Fatalf("heldReports after failed read = %v, want empty", workerStop.heldReports)
		}

		// Calling Pause again (already paused) or ReconcileRun finishes the report.
		_, err = f.mgr.Controls.Pause(ctx, run.ID, "operator pause")
		testutil.FailErr(t, "retry Pause", err)
		if len(workerStop.heldReports) != 1 {
			t.Fatalf("heldReports after retry Pause = %v, want 1", workerStop.heldReports)
		}
	})

	t.Run("app_ends_after_pause_commit_then_startup_reports", func(t *testing.T) {
		ctx := t.Context()
		f := newChildBindingFixture(t, manifest)
		run, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "pause crash",
		})
		testutil.FailErr(t, "start run", err)

		// Pause without Workers wired (simulates crash right after pause commit).
		_, err = f.mgr.Controls.Pause(ctx, run.ID, "operator pause")
		testutil.FailErr(t, "Pause before crash", err)

		// Startup wires Workers and calls RecoverOpenRuns.
		workerStop := &recordingWorkerStop{}
		f.mgr.Controls.Cleanup.Workers = workerStop
		testutil.FailErr(t, "RecoverOpenRuns after pause", f.mgr.Children.RecoverOpenRuns(ctx))
		if len(workerStop.heldReports) != 1 {
			t.Fatalf("heldReports after RecoverOpenRuns = %v, want 1", workerStop.heldReports)
		}
	})

	t.Run("running_worker_held_later_reconciles_paused_run", func(t *testing.T) {
		ctx := t.Context()
		f := newChildBindingFixture(t, manifest)
		workerStop := &recordingWorkerStop{}
		f.mgr.Controls.Cleanup.Workers = workerStop

		run, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "late worker hold",
		})
		testutil.FailErr(t, "start run", err)
		_, err = f.mgr.Controls.Pause(ctx, run.ID, "operator pause")
		testutil.FailErr(t, "Pause", err)
		if len(workerStop.heldReports) != 1 {
			t.Fatalf("initial heldReports = %v, want 1", workerStop.heldReports)
		}

		// When a running worker later returns to pending and is held by the pause trigger,
		// ReconcileRun is invoked again with the same occurrence ID.
		_, err = f.mgr.Children.ReconcileRun(ctx, run.ID)
		testutil.FailErr(t, "late ReconcileRun on paused run", err)
		if len(workerStop.heldReports) != 2 || workerStop.heldReports[0] != workerStop.heldReports[1] {
			t.Fatalf("heldReports = %v, want same occurrence ID on late hold", workerStop.heldReports)
		}
	})

	t.Run("resume_before_report_skips_paused_hold_report", func(t *testing.T) {
		ctx := t.Context()
		f := newChildBindingFixture(t, manifest)
		run, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "resume before report",
		})
		testutil.FailErr(t, "start run", err)
		_, err = f.mgr.Controls.Pause(ctx, run.ID, "operator pause")
		testutil.FailErr(t, "Pause", err)

		workerStop := &recordingWorkerStop{}
		f.mgr.Controls.Cleanup.Workers = workerStop
		_, err = f.mgr.Controls.Resume(ctx, run.ID)
		testutil.FailErr(t, "Resume before report", err)

		// Late ReconcileRun after Resume must see status=running under lock and write no paused report.
		_, err = f.mgr.Children.ReconcileRun(ctx, run.ID)
		testutil.FailErr(t, "ReconcileRun after Resume", err)
		if len(workerStop.heldReports) != 0 {
			t.Fatalf("heldReports after Resume = %v, want none", workerStop.heldReports)
		}
	})
}

func TestFailChildResumesWaitingParentInProductWiring(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:       "parent-fail-child-resumes",
		Version:  "1.0.0",
		Name:     "Parent Fail Child Resumes",
		Phases:   []string{"execute", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "execute",
				ActivityLabel: "Execute",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))

	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: parentManifest.ID, WorkflowVersion: parentManifest.Version, Request: "fail child",
	})
	testutil.FailErr(t, "start parent", err)
	child, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get child", err)
	if child == nil {
		t.Fatal("expected active child run")
	}

	failedChild, err := f.mgr.Controls.Fail(ctx, child.ID, api.WorkflowFailure{Code: "boom", Message: "child failed"})
	testutil.FailErr(t, "Fail child", err)
	if failedChild.Status != api.WorkflowRunStatusFailed {
		t.Fatalf("child status = %q, want failed", failedChild.Status)
	}

	resumedParent, err := f.wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload parent after child Fail", err)
	if resumedParent.Status != api.WorkflowRunStatusRunning || resumedParent.CurrentPhase != "execute" {
		t.Fatalf("parent = (%q, %q), want (running, execute)", resumedParent.Status, resumedParent.CurrentPhase)
	}
	vars, err := f.wfStore.Runs.GetScaffoldVars(ctx, parent.ID)
	testutil.FailErr(t, "get parent vars", err)
	if status, _ := runstate.DotPathString(vars, "child_run.status"); status != string(api.WorkflowRunStatusFailed) {
		t.Fatalf("child_run.status = %q, want failed", status)
	}

	// Repeating Fail on the already-failed child settles cleanly without hanging.
	repeated, err := f.mgr.Controls.Fail(ctx, child.ID, api.WorkflowFailure{Code: "boom", Message: "child failed"})
	testutil.FailErr(t, "repeat Fail child", err)
	if repeated.Status != api.WorkflowRunStatusFailed {
		t.Fatalf("repeated child status = %q, want failed", repeated.Status)
	}
}

func TestCancelParentPausedOnChildCancelsChildAndWorkersTogether(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:       "parent-cancel-tree",
		Version:  "1.0.0",
		Name:     "Parent Cancel Tree",
		Phases:   []string{"execute", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "execute",
				ActivityLabel: "Execute",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))
	workerStop := &recordingWorkerStop{}
	f.mgr.Controls.Cleanup.Workers = workerStop

	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "parent-cancel-tree", WorkflowVersion: "1.0.0", Request: "cancel tree",
	})
	testutil.FailErr(t, "start parent", err)
	child, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get child", err)
	if child == nil || child.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("expected running child, got %+v", child)
	}

	canceledParent, err := f.mgr.Controls.Cancel(ctx, parent.ID, "operator cancel")
	testutil.FailErr(t, "Cancel parent paused_on_child", err)
	if canceledParent.Status != api.WorkflowRunStatusCanceled {
		t.Fatalf("parent status = %q, want canceled", canceledParent.Status)
	}
	gotChild, err := f.wfStore.Runs.Get(ctx, child.ID)
	testutil.FailErr(t, "reload child after parent cancel", err)
	if gotChild.Status != api.WorkflowRunStatusCanceled {
		t.Fatalf("child status = %q, want canceled together with parent", gotChild.Status)
	}
	workerStop.mu.Lock()
	canceledWorkers := append([]string(nil), workerStop.canceled...)
	workerStop.mu.Unlock()
	if !slices.Contains(canceledWorkers, child.ID) {
		t.Fatalf("worker cancellations = %v, want child %q included", canceledWorkers, child.ID)
	}
}
