package workflowadmin_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type failingApprovalSessionStore struct {
	workflow.SessionReader
	err error
}

func (f failingApprovalSessionStore) Get(context.Context, string) (*wire.Session, error) {
	return nil, f.err
}

func registerAdvanceTestManifest(wfMgr *workflow.RunManager, manifest workflowdef.Manifest) {
	m := workflowdef.FinalizeManifest(manifest)
	all := wfMgr.Resolver.Overlay.All()
	if all == nil {
		all = map[string]workflowdef.Manifest{}
	}
	all[m.ID+"@"+m.Version] = m
	wfMgr.Resolver.Overlay = workflowdef.NewRegistry(all)
}

func TestTryAutoAdvancePreCommitAndFinalCommitPreserveAttemptEntryID(t *testing.T) {
	t.Run("AutoApproveOnPhase_failure_preserves_prior_entry_across_same_visit_revision_bump", testAutoApproveFailurePreservesPriorEntry)
	t.Run("final_commit_failure_preserves_prior_entry", testFinalCommitFailurePreservesPriorEntry)
	t.Run("CommitMessages_failure_with_unrelated_write_and_same_name_reentry_preserves_attempt_entry", testCommitMessagesFailureReentryPreservesAttemptEntry)
}

func testAutoApproveFailurePreservesPriorEntry(t *testing.T) {
	f := newRoutesFixture(t, nil)
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	condReg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	wfMgr.SetConditionRegistry(condReg)

	registerAdvanceTestManifest(wfMgr, workflowdef.Manifest{
		ID: "precommit-auto-approve-flow", Version: "1.0.0", Name: "Precommit Auto Approve Flow",
		Phases:     []string{"step1", "approve", "done"},
		Controls:   workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		Parameters: map[string]workflowdef.WorkflowParameter{"auto_approve": {Type: "boolean"}},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "step1", ActivityLabel: "Step 1",
				OnEnter:            workflowdef.PhaseOnEnter{PromptCoordinator: true},
				CompleteWhen:       "evidence_passed:ready",
				AdvanceWhenGateMet: wire.AdvanceWhenGateMetAuto,
				Next:               "approve",
			},
			{
				ID: "approve", ActivityLabel: "Approve",
				HumanApproval: &workflowdef.HumanApprovalConfig{},
				CompleteWhen:  "human_approval",
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})

	sess, err := f.sessions.Sessions.Create(ctx, wire.CreateSessionRequest{ProjectID: f.project.ID, Posture: wire.SessionPostureBuild}, f.project.ID)
	testutil.FailErr(t, "CreateForProject", err)
	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "precommit-auto-approve-flow", WorkflowVersion: "1.0.0", Request: "go",
		Parameters: map[string]string{"auto_approve": "true"},
	})
	testutil.FailErr(t, "StartHuman", err)

	vars, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	knownEntryID := runstate.PhaseWakeFromVars(vars, run).EntryID
	if knownEntryID <= 0 {
		t.Fatalf("expected positive knownEntryID, got %d", knownEntryID)
	}
	vars = runstate.SetHostVar(vars, "unrelated.marker", "bumped")
	vars = runstate.SetGateSatisfied(vars, "evidence_passed:ready", true)
	testutil.FailErr(t, "UpdateVars", wfMgr.Store.State.UpdateVars(ctx, run, f.workDir, vars))
	if run.Revision <= knownEntryID {
		t.Fatalf("expected run.Revision (%d) > knownEntryID (%d)", run.Revision, knownEntryID)
	}

	// Force AutoApproveOnPhase to fail before commit.
	injected := errors.New("approval session lookup failed")
	origSessions := wfMgr.Approvals.Sessions
	wfMgr.Approvals.Sessions = failingApprovalSessionStore{SessionReader: origSessions, err: injected}
	defer func() { wfMgr.Approvals.Sessions = origSessions }()

	gotRun, gotEntryID, advErr := wfMgr.Phases.TryAutoAdvanceWithEntry(ctx, run.ID)
	if !errors.Is(advErr, injected) {
		t.Fatalf("TryAutoAdvanceWithEntry err = %v, want %v", advErr, injected)
	}
	if gotRun == nil || gotRun.CurrentPhase != "step1" {
		t.Fatalf("gotRun = %+v, want pre-mutation step1", gotRun)
	}
	if gotEntryID != knownEntryID {
		t.Fatalf("gotEntryID = %d, want pre-mutation attempt entry %d (revision=%d)", gotEntryID, knownEntryID, run.Revision)
	}
}

func testFinalCommitFailurePreservesPriorEntry(t *testing.T) {
	f := newRoutesFixture(t, nil)
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	condReg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	wfMgr.SetConditionRegistry(condReg)

	registerAdvanceTestManifest(wfMgr, workflowdef.Manifest{
		ID: "final-commit-fail-flow", Version: "1.0.0", Name: "Final Commit Fail Flow",
		Phases:   []string{"only"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "only", ActivityLabel: "Only",
				OnEnter:            workflowdef.PhaseOnEnter{PromptCoordinator: true},
				CompleteWhen:       "evidence_passed:ready",
				AdvanceWhenGateMet: wire.AdvanceWhenGateMetAuto,
				Next:               "",
			},
		},
	})

	sess, err := f.sessions.Sessions.Create(ctx, wire.CreateSessionRequest{ProjectID: f.project.ID, Posture: wire.SessionPostureBuild}, f.project.ID)
	testutil.FailErr(t, "CreateForProject", err)
	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "final-commit-fail-flow", WorkflowVersion: "1.0.0", Request: "go",
	})
	testutil.FailErr(t, "StartHuman", err)

	vars, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	knownEntryID := runstate.PhaseWakeFromVars(vars, run).EntryID
	vars = runstate.SetGateSatisfied(vars, "evidence_passed:ready", true)
	testutil.FailErr(t, "UpdateVars", wfMgr.Store.State.UpdateVars(ctx, run, f.workDir, vars))

	_, err = f.sessions.DB().ExecContext(ctx, `
		CREATE TRIGGER fail_final_complete_commit
		BEFORE UPDATE ON workflow_runs
		WHEN NEW.status = 'complete'
		BEGIN
			SELECT RAISE(ABORT, 'injected final commit failure');
		END;`)
	testutil.FailErr(t, "create trigger", err)

	gotRun, gotEntryID, advErr := wfMgr.Phases.TryAutoAdvanceWithEntry(ctx, run.ID)
	if advErr == nil {
		t.Fatal("expected final commit error, got nil")
	}
	if gotRun == nil || gotRun.CurrentPhase != "only" {
		t.Fatalf("gotRun = %+v, want pre-mutation phase only", gotRun)
	}
	if gotEntryID != knownEntryID {
		t.Fatalf("gotEntryID = %d, want knownEntryID = %d", gotEntryID, knownEntryID)
	}

	// Terminal control: remove trigger, complete run, verify subsequent call returns (run, 0, nil).
	_, err = f.sessions.DB().ExecContext(ctx, `DROP TRIGGER fail_final_complete_commit`)
	testutil.FailErr(t, "drop trigger", err)
	completed, _, err := wfMgr.Phases.TryAutoAdvanceWithEntry(ctx, run.ID)
	testutil.FailErr(t, "complete run", err)
	if completed.Status != wire.WorkflowRunStatusComplete {
		t.Fatalf("status = %s, want complete", completed.Status)
	}
	termRun, termEntry, termErr := wfMgr.Phases.TryAutoAdvanceWithEntry(ctx, run.ID)
	testutil.FailErr(t, "terminal TryAutoAdvanceWithEntry", termErr)
	if termRun.Status != wire.WorkflowRunStatusComplete || termEntry != 0 {
		t.Fatalf("terminal result = (%s, %d), want (complete, 0)", termRun.Status, termEntry)
	}
}

func testCommitMessagesFailureReentryPreservesAttemptEntry(t *testing.T) {
	f := newRoutesFixture(t, nil)
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	condReg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	wfMgr.SetConditionRegistry(condReg)

	registerAdvanceTestManifest(wfMgr, workflowdef.Manifest{
		ID: "reentry-commitmsg-fail-flow", Version: "1.0.0", Name: "Reentry CommitMessages Fail Flow",
		Phases:   []string{"work", "review", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "work", ActivityLabel: "Work",
				OnEnter:            workflowdef.PhaseOnEnter{PromptCoordinator: true},
				CompleteWhen:       "evidence_passed:work_done",
				AdvanceWhenGateMet: wire.AdvanceWhenGateMetAuto,
				Next:               "review",
			},
			{
				ID: "review", ActivityLabel: "Review",
				OnEnter:      workflowdef.PhaseOnEnter{PromptCoordinator: true},
				CompleteWhen: "evidence_passed:review_done",
				Next:         "done",
				Transitions: []workflowdef.PhaseTransitionDef{
					{ID: "rework", To: "work", Actors: []string{workflowdef.TransitionActorHuman}},
				},
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})

	sess, err := f.sessions.Sessions.Create(ctx, wire.CreateSessionRequest{ProjectID: f.project.ID, Posture: wire.SessionPostureBuild}, f.project.ID)
	testutil.FailErr(t, "CreateForProject", err)
	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "reentry-commitmsg-fail-flow", WorkflowVersion: "1.0.0", Request: "go",
	})
	testutil.FailErr(t, "StartHuman", err)

	vars1, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars entry 1", err)
	firstWorkEntry := runstate.PhaseWakeFromVars(vars1, run).EntryID

	// Leave work -> review, then re-enter same-name phase work via choice.
	vars1 = runstate.SetGateSatisfied(vars1, "evidence_passed:work_done", true)
	testutil.FailErr(t, "satisfy work_done", wfMgr.Store.State.UpdateVars(ctx, run, f.workDir, vars1))
	run, _, err = wfMgr.Phases.TryAutoAdvanceWithEntry(ctx, run.ID)
	testutil.FailErr(t, "advance work -> review", err)
	if run.CurrentPhase != "review" {
		t.Fatalf("phase = %s, want review", run.CurrentPhase)
	}

	run, err = wfMgr.Phases.FireTransition(ctx, run.ID, "rework", workflowdef.TransitionActorHuman)
	testutil.FailErr(t, "FireTransition rework -> work", err)
	if run.CurrentPhase != "work" {
		t.Fatalf("phase after rework = %s, want work", run.CurrentPhase)
	}

	vars2, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars entry 2", err)
	reenteredWorkEntry := runstate.PhaseWakeFromVars(vars2, run).EntryID
	if reenteredWorkEntry <= firstWorkEntry {
		t.Fatalf("reenteredWorkEntry (%d) must exceed firstWorkEntry (%d)", reenteredWorkEntry, firstWorkEntry)
	}

	// Perform an unrelated same-visit write and satisfy gate.
	vars2 = runstate.SetHostVar(vars2, "unrelated.write", "v2")
	vars2 = runstate.SetGateSatisfied(vars2, "evidence_passed:work_done", true)
	testutil.FailErr(t, "UpdateVars reentered work", wfMgr.Store.State.UpdateVars(ctx, run, f.workDir, vars2))
	if run.Revision <= reenteredWorkEntry {
		t.Fatalf("expected run.Revision (%d) > reenteredWorkEntry (%d)", run.Revision, reenteredWorkEntry)
	}

	_, err = f.sessions.DB().ExecContext(ctx, `
		CREATE TRIGGER fail_review_commit
		BEFORE UPDATE ON workflow_runs
		WHEN NEW.current_phase = 'review'
		BEGIN
			SELECT RAISE(ABORT, 'injected CommitMessages failure');
		END;`)
	testutil.FailErr(t, "create trigger", err)

	gotRun, gotEntryID, advErr := wfMgr.Phases.TryAutoAdvanceWithEntry(ctx, run.ID)
	if advErr == nil {
		t.Fatal("expected CommitMessages failure, got nil")
	}
	if gotRun == nil || gotRun.CurrentPhase != "work" {
		t.Fatalf("gotRun = %+v, want work", gotRun)
	}
	if gotEntryID != reenteredWorkEntry {
		t.Fatalf("gotEntryID = %d, want reenteredWorkEntry = %d (first=%d rev=%d)", gotEntryID, reenteredWorkEntry, firstWorkEntry, run.Revision)
	}
}
