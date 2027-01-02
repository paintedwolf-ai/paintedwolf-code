package workflow

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type childBindingFixture struct {
	db        *db.Store
	mgr       *RunManager
	wfStore   *runstate.Repository
	sessStore *store.Repositories
	sess      *api.Session
	dir       string
}

func newChildBindingFixture(t *testing.T, manifests ...workflowdef.Manifest) *childBindingFixture {
	t.Helper()
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "child-binding.db")
	sessStore := store.NewSQL(sqlDB)
	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	regMap := make(map[string]workflowdef.Manifest, len(manifests))
	for _, m := range manifests {
		fm := workflowdef.FinalizeManifest(m)
		regMap[workflowdef.ManifestKey(fm.ID, fm.Version)] = fm
	}
	wfStore := testRunStore(t, sqlDB)
	mgr := NewManager(wfStore, sessStore, workflowdef.NewRegistry(regMap), nil)
	setTestRegistry(t, mgr, nil, conditionstest.Dependencies())

	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	return &childBindingFixture{db: sqlDB, mgr: mgr, wfStore: wfStore, sessStore: sessStore, sess: sess, dir: dir}
}

func simpleChildManifest(id string) workflowdef.Manifest {
	return workflowdef.Manifest{
		ID:      id,
		Version: "1.0.0",
		Name:    "Child " + id,
		Phases:  []string{"work", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", ActivityLabel: "Work", Next: "done"},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
}

type failNthStartChild struct {
	runstate.StartsRepository
	failOn int
	calls  int
	err    error
}

func (f *failNthStartChild) StartChild(ctx context.Context, parent, child *api.WorkflowRun, mutation runstate.ChildStartMutation) error {
	f.calls++
	if f.failOn > 0 && f.calls >= f.failOn {
		return f.err
	}
	return f.StartsRepository.StartChild(ctx, parent, child, mutation)
}

func TestPhaseBCoordinatorChildDoesNotInheritPhaseACompleteOnPauseResume(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:       "parent-ab-coord",
		Version:  "1.0.0",
		Name:     "Parent AB Coordinator",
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
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerCoordinatorTool,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))

	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "parent-ab-coord", WorkflowVersion: "1.0.0", Request: "ab coord",
	})
	testutil.FailErr(t, "start parent", err)

	// Phase A starts child X; complete child X -> parent advances to phase_b.
	childA, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get child A", err)
	if childA == nil {
		t.Fatal("expected phase_a child run")
	}
	_, err = f.mgr.Phases.Advance(ctx, childA.ID)
	testutil.FailErr(t, "complete child A", err)

	got, err := f.wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload parent in phase_b", err)
	if got.CurrentPhase != "phase_b" || got.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("parent after child A = (%q, %q), want (phase_b, running)", got.CurrentPhase, got.Status)
	}

	// Pause and resume in phase_b BEFORE coordinator invokes child X.
	_, err = f.mgr.Controls.Pause(ctx, parent.ID, "user pause in phase_b")
	testutil.FailErr(t, "pause in phase_b", err)
	resumed, err := f.mgr.Controls.Resume(ctx, parent.ID)
	testutil.FailErr(t, "resume in phase_b", err)

	if resumed.CurrentPhase != "phase_b" || resumed.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("phase_b inherited phase_a child completion on resume: phase=%q status=%q", resumed.CurrentPhase, resumed.Status)
	}
	vars, err := f.wfStore.Runs.GetScaffoldVars(ctx, parent.ID)
	testutil.FailErr(t, "get vars in phase_b", err)
	if status, _ := runstate.DotPathString(vars, "child_run.status"); status != "" {
		t.Fatalf("phase_b child_run.status = %q, want empty", status)
	}
}

func TestPhaseBOnEnterStartFailureDoesNotPassOnPhaseAChild(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:       "parent-ab-onenter",
		Version:  "1.0.0",
		Name:     "Parent AB OnEnter",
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
	failStarts := &failNthStartChild{
		StartsRepository: f.mgr.Children.Starts,
		failOn:           2,
		err:              errors.New("child-y start failed"),
	}
	f.mgr.Children.Starts = failStarts

	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "parent-ab-onenter", WorkflowVersion: "1.0.0", Request: "ab onenter",
	})
	testutil.FailErr(t, "start parent", err)

	childA, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get child A", err)
	// Completing child A advances parent into phase_b, where StartChild for child-y must be attempted and fail.
	_, advErr := f.mgr.Phases.Advance(ctx, childA.ID)
	if !errors.Is(advErr, failStarts.err) {
		t.Fatalf("Advance child A err = %v, want %v", advErr, failStarts.err)
	}
	if failStarts.calls != 2 {
		t.Fatalf("StartChild calls = %d, want 2 (second child must be attempted)", failStarts.calls)
	}

	got, err := f.wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload parent in phase_b", err)
	if got.CurrentPhase != "phase_b" {
		t.Fatalf("parent phase = %q, want phase_b", got.CurrentPhase)
	}
	// Gate must remain CLOSED (must NOT pass on phase_a's completed child).
	if _, err := f.mgr.Phases.Advance(ctx, parent.ID); err == nil {
		t.Fatal("phase_b advanced on phase_a's completed child after phase_b start failed")
	}
}

func TestReenteredPhaseWithFailingSecondChildStartKeepsGateClosed(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:       "parent-reenter-child",
		Version:  "1.0.0",
		Name:     "Parent Reenter Child",
		Phases:   []string{"execute", "review", "done"},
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
				Next:          "review",
			},
			{
				ID:            "review",
				ActivityLabel: "Review",
				CompleteWhen:  "var_truthy:review_done",
				Transitions: []workflowdef.PhaseTransitionDef{{
					ID: "rework", Label: "Rework", To: "execute", Actors: []string{workflowdef.TransitionActorHuman},
				}},
				Next: "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))
	startErr := errors.New("second execute child start failed")
	f.mgr.Children.Starts = &failNthStartChild{
		StartsRepository: f.mgr.Children.Starts,
		failOn:           2,
		err:              startErr,
	}

	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "parent-reenter-child", WorkflowVersion: "1.0.0", Request: "reenter execute",
	})
	testutil.FailErr(t, "start parent", err)
	child1, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get first child", err)
	_, err = f.mgr.Phases.Advance(ctx, child1.ID)
	testutil.FailErr(t, "complete first child", err)

	// Re-enter execute; second StartChild fails.
	_, err = f.mgr.Phases.FireTransition(ctx, parent.ID, "rework", workflowdef.TransitionActorHuman)
	if !errors.Is(err, startErr) {
		t.Fatalf("rework entry err = %v, want %v", err, startErr)
	}
	if _, err := f.mgr.Phases.Advance(ctx, parent.ID); err == nil {
		t.Fatal("re-entered execute advanced on first visit's completed child")
	}
	vars, err := f.wfStore.Runs.GetScaffoldVars(ctx, parent.ID)
	testutil.FailErr(t, "get vars after failed rework start", err)
	execDef, _ := workflowdef.FinalizeManifest(parentManifest).PhaseByID("execute")
	if !workflowphases.NeedsPhaseEnterChildInvoke(execDef, vars) {
		t.Fatal("expected NeedsPhaseEnterChildInvoke true after failed rework start")
	}
}

func TestFailedChildInPhaseADoesNotFailPhaseB(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:      "parent-failed-a-to-b",
		Version: "1.0.0",
		Name:    "Parent Failed A To B",
		Phases:  []string{"phase_a", "phase_b", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "phase_a",
				ActivityLabel: "Phase A",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				Gates:         []string{"child_run_complete"},
				Transitions: []workflowdef.PhaseTransitionDef{{
					ID: "skip_to_b", Label: "Skip", To: "phase_b", Actors: []string{workflowdef.TransitionActorHuman},
				}},
				Next: "phase_b",
			},
			{
				ID:            "phase_b",
				ActivityLabel: "Phase B",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerCoordinatorTool,
				Gates:         []string{"child_run_complete"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))
	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "parent-failed-a-to-b", WorkflowVersion: "1.0.0", Request: "failed a to b",
	})
	testutil.FailErr(t, "start parent", err)
	childA, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get child A", err)
	_, err = f.mgr.Controls.Fail(ctx, childA.ID, api.WorkflowFailure{Code: "boom", Message: "failed in A"})
	testutil.FailErr(t, "fail child A", err)

	_, err = f.mgr.Phases.FireTransition(ctx, parent.ID, "skip_to_b", workflowdef.TransitionActorHuman)
	testutil.FailErr(t, "transition to phase_b", err)

	vars, err := f.wfStore.Runs.GetScaffoldVars(ctx, parent.ID)
	testutil.FailErr(t, "get phase_b vars", err)
	ok, err := f.mgr.Phases.Registry.Evaluate("child_run_failed", conditions.EvalContext{
		Ctx: ctx, WorkflowRunID: parent.ID, Vars: vars,
	})
	testutil.FailErr(t, "evaluate child_run_failed in phase_b", err)
	if ok {
		t.Fatal("child_run_failed was true in phase_b from phase_a's failed child")
	}
}

type failOnceGetRun struct {
	runstate.RunsRepository
	targetID string
	failed   bool
	err      error
}

func (f *failOnceGetRun) Get(ctx context.Context, id string) (*api.WorkflowRun, error) {
	if !f.failed && id == f.targetID {
		f.failed = true
		return nil, f.err
	}
	return f.RunsRepository.Get(ctx, id)
}

func TestUpgrade102BackfillsPausedChildIDAndPreventsDuplicateChildAfterHoldResume(t *testing.T) {
	ctx := t.Context()
	src, err := os.ReadFile(filepath.Join("..", "..", "testdata", "upgrade-corpus", "1.0.2", "store.db"))
	testutil.FailErr(t, "read 1.0.2 corpus store", err)
	storePath := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy 1.0.2 corpus store", os.WriteFile(storePath, src, 0o600))

	// Seed legacy 1.0.2 workflow runs before upgrade:
	// 1. paused_on_child parent with no child_run.id and a completed child.
	// 2. paused_on_child parent with no child row (must stay untouched).
	// 3. running parent with a completed child (must stay untouched).
	raw, err := sql.Open("sqlite", storePath)
	testutil.FailErr(t, "open raw 1.0.2 store", err)
	var projectID, ownerPersonID string
	testutil.FailErr(t, "find existing session in 1.0.2 store", raw.QueryRowContext(
		ctx, `SELECT project_id, owner_person_id FROM sessions LIMIT 1`,
	).Scan(&projectID, &ownerPersonID))
	now := time.Now().UTC().Format(time.RFC3339)
	insertLegacySession := func(sessID string) {
		t.Helper()
		_, execErr := raw.ExecContext(ctx, `
			INSERT INTO sessions (id, project_id, owner_person_id, posture, status, created_at, activity_at, updated_at)
			VALUES (?, ?, ?, 'orchestrate', 'idle', ?, ?, ?)`,
			sessID, projectID, ownerPersonID, now, now, now)
		testutil.FailErr(t, "insert legacy session "+sessID, execErr)
	}
	insertLegacySession("legacy-sess-1")
	insertLegacySession("legacy-sess-2")
	insertLegacySession("legacy-sess-3")
	insertLegacyRun := func(id, sessID, status, parentID, phase, varsJSON string) {
		t.Helper()
		var p, completedAt sql.NullString
		if parentID != "" {
			p = sql.NullString{String: parentID, Valid: true}
		}
		if status == "complete" || status == "failed" || status == "canceled" || status == "interrupted" {
			completedAt = sql.NullString{String: now, Valid: true}
		}
		_, execErr := raw.ExecContext(ctx, `
			INSERT INTO workflow_runs (
				id, session_id, project_id, workflow_id, workflow_version, attach_policy, status,
				parent_run_id, revision, current_phase, project_dir, vars_json, created_at, updated_at, completed_at
			) VALUES (?, ?, ?, ?, '1.0.0', '', ?, ?, 1, ?, '', ?, ?, ?, ?)`,
			id, sessID, projectID, func() string {
				if parentID != "" {
					return "child-x"
				}
				return "parent-legacy-102"
			}(), status, p, phase, varsJSON, now, now, completedAt)
		testutil.FailErr(t, "insert legacy run "+id, execErr)
	}
	insertLegacyRun("legacy-parent-1", "legacy-sess-1", "paused_on_child", "", "execute", `{"request":"legacy"}`)
	insertLegacyRun("legacy-child-1", "legacy-sess-1", "complete", "legacy-parent-1", "done", `{}`)
	insertLegacyRun("legacy-parent-no-child", "legacy-sess-2", "paused_on_child", "", "execute", `{"request":"alone"}`)
	insertLegacyRun("legacy-parent-running", "legacy-sess-3", "running", "", "execute", `{"request":"active"}`)
	insertLegacyRun("legacy-child-2", "legacy-sess-3", "complete", "legacy-parent-running", "done", `{}`)
	testutil.FailErr(t, "close raw 1.0.2 store", raw.Close())

	// Upgrade the real 1.0.2 store to current revision.
	testutil.FailErr(t, "UpgradeStaged 1.0.2 store", db.UpgradeStaged(ctx, storePath))
	sqlDB := testdbfixture.OpenPath(t, storePath)

	// Verify backfill touched ONLY the paused_on_child parent that had a child.
	wfStore := testRunStore(t, sqlDB)
	vars1, err := wfStore.Runs.GetScaffoldVars(ctx, "legacy-parent-1")
	testutil.FailErr(t, "get upgraded legacy-parent-1 vars", err)
	if got := ChildRunIDFromVars(vars1); got != "legacy-child-1" {
		t.Fatalf("upgraded legacy-parent-1 child_run.id = %q, want legacy-child-1", got)
	}
	var noChildVars, runningVars string
	testutil.FailErr(t, "read legacy-parent-no-child vars", sqlDB.QueryRowContext(
		ctx, `SELECT vars_json FROM workflow_runs WHERE id = 'legacy-parent-no-child'`,
	).Scan(&noChildVars))
	if noChildVars != `{"request":"alone"}` {
		t.Fatalf("legacy-parent-no-child vars_json changed to %s, want unchanged", noChildVars)
	}
	testutil.FailErr(t, "read legacy-parent-running vars", sqlDB.QueryRowContext(
		ctx, `SELECT vars_json FROM workflow_runs WHERE id = 'legacy-parent-running'`,
	).Scan(&runningVars))
	if runningVars != `{"request":"active"}` {
		t.Fatalf("legacy-parent-running vars_json changed to %s, want unchanged", runningVars)
	}

	// Build a RunManager over the upgraded store, fail one child read at startup so
	// holdUnrecoverableRun pauses the parent, then resume: still only 1 child.
	parentManifest := workflowdef.Manifest{
		ID:       "parent-legacy-102",
		Version:  "1.0.0",
		Name:     "Parent Legacy 102",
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
	regMap := map[string]workflowdef.Manifest{
		workflowdef.ManifestKey(parentManifest.ID, parentManifest.Version): workflowdef.FinalizeManifest(parentManifest),
		workflowdef.ManifestKey("child-x", "1.0.0"):                        workflowdef.FinalizeManifest(simpleChildManifest("child-x")),
	}
	sessStore := store.NewSQL(sqlDB)
	mgr := NewManager(wfStore, sessStore, workflowdef.NewRegistry(regMap), nil)
	setTestRegistry(t, mgr, nil, conditionstest.Dependencies())

	origRuns := mgr.Children.Runs
	mgr.Children.Runs = &failOnceGetRun{RunsRepository: origRuns, targetID: "legacy-child-1", err: errors.New("transient read failure")}
	testutil.FailErr(t, "RecoverOpenRuns with failing child read", mgr.Children.RecoverOpenRuns(ctx))
	mgr.Children.Runs = origRuns

	held, err := wfStore.Runs.Get(ctx, "legacy-parent-1")
	testutil.FailErr(t, "get held legacy-parent-1", err)
	if held.Status != api.WorkflowRunStatusPaused {
		t.Fatalf("legacy-parent-1 status after failed recovery read = %q, want paused", held.Status)
	}

	resumed, err := mgr.Controls.Resume(ctx, "legacy-parent-1")
	testutil.FailErr(t, "Resume held legacy-parent-1", err)
	if resumed.CurrentPhase != "done" || resumed.Status != api.WorkflowRunStatusComplete {
		t.Fatalf("resumed legacy-parent-1 = (%q, %q), want (done, complete)", resumed.CurrentPhase, resumed.Status)
	}
	var childCount int
	testutil.FailErr(t, "count children of legacy-parent-1", sqlDB.QueryRowContext(
		ctx, `SELECT COUNT(*) FROM workflow_runs WHERE parent_run_id = 'legacy-parent-1'`,
	).Scan(&childCount))
	if childCount != 1 {
		t.Fatalf("children of legacy-parent-1 = %d, want 1 (no duplicate child after hold+resume)", childCount)
	}
}

func TestChildOwnBlueprintClearsPendingPathForNextStart(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:       "parent-own-child",
		Version:  "1.0.0",
		Name:     "Parent Own Child",
		Phases:   []string{"invoke", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "invoke",
				ActivityLabel: "Invoke",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-own", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintOwn,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	childManifest := workflowdef.Manifest{
		ID:        "child-own",
		Version:   "1.0.0",
		Name:      "Child Own Blueprint",
		Blueprint: &workflowdef.BlueprintDef{},
		Phases:    []string{"done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	normalManifest := workflowdef.Manifest{
		ID:        "normal-plan",
		Version:   "1.0.0",
		Name:      "Normal Plan",
		Blueprint: &workflowdef.BlueprintDef{},
		Phases:    []string{"work", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", ActivityLabel: "Work", Next: "done"},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}

	f := newChildBindingFixture(t, parentManifest, childManifest, normalManifest)
	bpMgr := blueprint.NewManager(blueprint.NewFileStore(func(context.Context, string) (string, error) { return f.dir, nil }))
	f.mgr.Blueprints.Getter = bpMgr
	f.mgr.Blueprints.Creator = blueprint.WorkflowBlueprintCreator{Manager: bpMgr}
	f.mgr.Blueprints.Scaffold.Store = workflowpersistence.NewSessionScaffoldSQLStore(f.db)

	seed, err := bpMgr.Create(ctx, testdbseed.DefaultProjectID, "Pending Child Plan", "", "child-own", "# Pending Child Plan\n")
	testutil.FailErr(t, "create pending blueprint seed", err)
	testutil.FailErr(t, "set pending blueprint launch path", f.mgr.Blueprints.Scaffold.SetPendingBlueprintLaunchPath(ctx, f.sess.ID, seed.Path))

	parentRun, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: parentManifest.ID, WorkflowVersion: parentManifest.Version,
	})
	testutil.FailErr(t, "start parent workflow", err)

	childRun, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parentRun.ID)
	testutil.FailErr(t, "read child run", err)
	if childRun == nil || childRun.BlueprintPath != seed.Path {
		t.Fatalf("child run = %+v, want blueprint path %q", childRun, seed.Path)
	}
	if remaining := f.mgr.Blueprints.Scaffold.PendingBlueprintLaunchPath(ctx, f.sess.ID); remaining != "" {
		t.Fatalf("pending blueprint launch path after child start = %q, want cleared", remaining)
	}

	// Mark the seed non-draft (simulating a plan already in use) and verify both:
	// (1) a normal start in the same chat succeeds with a fresh plan after child cleared pending, and
	// (2) even if pending still pointed at the already-owned plan, the next start passes over it.
	approved := string(api.BlueprintStatusApproved)
	_, err = bpMgr.Update(ctx, testdbseed.DefaultProjectID, seed.Path, nil, &approved)
	testutil.FailErr(t, "mark child blueprint approved", err)

	nextRun, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: normalManifest.ID, WorkflowVersion: normalManifest.Version, Request: "fresh normal run",
	})
	testutil.FailErr(t, "normal start after child start", err)
	if nextRun.BlueprintPath == "" || nextRun.BlueprintPath == seed.Path {
		t.Fatalf("normal start blueprint path = %q, want fresh path distinct from %q", nextRun.BlueprintPath, seed.Path)
	}

	// Re-arm stale pending path belonging to childRun and confirm ResolvePlanForStart passes over it.
	testutil.FailErr(t, "re-arm stale pending path", f.mgr.Blueprints.Scaffold.SetPendingBlueprintLaunchPath(ctx, f.sess.ID, seed.Path))
	resolved, err := f.mgr.Blueprints.ResolvePlanForStart(ctx, api.StartWorkflowRunRequest{Request: "pass over owned"}, testdbseed.DefaultProjectID, "", normalManifest.ID, f.sess.ID, "")
	testutil.FailErr(t, "ResolvePlanForStart over owned pending path", err)
	if resolved == "" || resolved == seed.Path {
		t.Fatalf("ResolvePlanForStart = %q, want fresh path skipping owned %q", resolved, seed.Path)
	}
}
