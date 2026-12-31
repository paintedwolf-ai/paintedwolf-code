package blueprints_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprintfile"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowblueprints "github.com/lycaon/lycaon/internal/workflow/blueprints"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestLaunchSourceCompatible(t *testing.T) {
	if !workflowblueprints.LaunchSourceCompatible(settingsoverlay.Rel("blueprints/a.md")) {
		t.Fatal("expected convention path compatible")
	}
	if workflowblueprints.LaunchSourceCompatible("@plan") {
		t.Fatal("@plan must be rejected")
	}
	if workflowblueprints.LaunchSourceCompatible(settingsoverlay.Rel("options-selection.md")) {
		t.Fatal("non-convention path must be rejected")
	}
}

func TestLaunchFromBlueprintCopiesFile(t *testing.T) {
	mgr, sessionID, projectDir, repositories := testWorkflowManager(t)
	ctx := context.Background()
	run, err := mgr.Starts.StartHuman(ctx, sessionID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1",
	})
	testutil.FailErr(t, "StartHuman", err)
	blueprintMgr, ok := mgr.Blueprints.Getter.(*blueprint.Manager)
	if !ok || blueprintMgr == nil {
		t.Fatal("expected the blueprint manager as the run manager's getter")
	}
	source, err := blueprintMgr.Get(ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "Get source", err)
	content := blueprint.ResetToDraftFrontmatter("# Source\n\n## Goal\nkeep\n")
	source, err = blueprintMgr.Update(ctx, run.ProjectID, source.Path, &content, nil)
	testutil.FailErr(t, "Update source", err)

	target, err := workflowblueprints.ResolveLaunchTarget(source.Path, "plan", mgr.Resolver.Overlay.List())
	testutil.FailErr(t, "workflowblueprints.ResolveLaunchTarget", err)

	sess2, err := repositories.Sessions.Create(ctx, api.CreateSessionRequest{
		ProjectID: run.ProjectID,
		Posture:   api.SessionPostureSpec,
	}, run.ProjectID)
	testutil.FailErr(t, "Create session", err)
	launched, seed, err := mgr.Blueprints.LaunchFromBlueprint(ctx, sess2.ID, source, target, blueprintMgr, projectDir, false)
	testutil.FailErr(t, "LaunchFromBlueprint", err)
	if seed.Path == source.Path {
		t.Fatal("launch must mint a new path")
	}
	if launched == nil || launched.BlueprintPath != seed.Path {
		t.Fatalf("run path = %q want %q", launched.BlueprintPath, seed.Path)
	}
	reloaded, err := blueprintMgr.Get(ctx, run.ProjectID, source.Path)
	testutil.FailErr(t, "reload source", err)
	if reloaded.Content != source.Content {
		t.Fatal("source content must be unchanged")
	}
	copied, err := blueprintMgr.Get(ctx, run.ProjectID, seed.Path)
	testutil.FailErr(t, "read copied draft", err)
	copiedMeta, copiedBody := blueprintfile.SplitMarkdownFrontmatter(copied.Content)
	sourceMeta, sourceBody := blueprintfile.SplitMarkdownFrontmatter(source.Content)
	if copied.Status != api.BlueprintStatusDraft || copiedBody != sourceBody {
		t.Fatalf("copied draft = (status %q, body %q), want (draft, %q)", copied.Status, copiedBody, sourceBody)
	}
	if copiedMeta["id"] == nil || copiedMeta["id"] == sourceMeta["id"] {
		t.Fatalf("copied draft id = %v, want one of its own beside source id %v", copiedMeta["id"], sourceMeta["id"])
	}
}

func TestLaunchFromBlueprintDeferStartArmsPendingPath(t *testing.T) {
	mgr, sessionID, projectDir, repositories := testWorkflowManager(t)
	ctx := context.Background()
	run, err := mgr.Starts.StartHuman(ctx, sessionID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1",
	})
	testutil.FailErr(t, "StartHuman", err)
	blueprintMgr, ok := mgr.Blueprints.Getter.(*blueprint.Manager)
	if !ok || blueprintMgr == nil {
		t.Fatal("expected the blueprint manager as the run manager's getter")
	}
	source, err := blueprintMgr.Get(ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "Get source", err)
	content := blueprint.ResetToDraftFrontmatter("# Deferred\n\n## Goal\nseed\n")
	source, err = blueprintMgr.Update(ctx, run.ProjectID, source.Path, &content, nil)
	testutil.FailErr(t, "Update source", err)

	target, err := workflowblueprints.ResolveLaunchTarget(source.Path, "plan", mgr.Resolver.Overlay.List())
	testutil.FailErr(t, "workflowblueprints.ResolveLaunchTarget", err)

	sess2, err := repositories.Sessions.Create(ctx, api.CreateSessionRequest{
		ProjectID: run.ProjectID,
		Posture:   api.SessionPostureSpec,
	}, run.ProjectID)
	testutil.FailErr(t, "Create session", err)
	ambient, err := mgr.Ambient.StartAmbient(ctx, sess2.ID, "implement", "1.0.0")
	testutil.FailErr(t, "StartAmbient", err)

	launched, seed, err := mgr.Blueprints.LaunchFromBlueprint(ctx, sess2.ID, source, target, blueprintMgr, projectDir, true)
	testutil.FailErr(t, "LaunchFromBlueprint defer", err)
	if launched != nil {
		t.Fatal("defer_start must not start a run")
	}
	if seed == nil || seed.Path == "" {
		t.Fatal("expected seed path")
	}

	started, err := mgr.Starts.StartHuman(ctx, sess2.ID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1",
	})
	testutil.FailErr(t, "StartHuman after defer", err)
	if started.BlueprintPath != seed.Path {
		t.Fatalf("started path = %q want seed %q", started.BlueprintPath, seed.Path)
	}
	ambient, err = mgr.Store.Runs.Get(ctx, ambient.ID)
	testutil.FailErr(t, "Get ambient", err)
	if ambient.Status != api.WorkflowRunStatusCanceled {
		t.Fatalf("ambient status = %q want canceled", ambient.Status)
	}
}

func TestLaunchFromBlueprintRetryUsesWaitingPlanAfterStartFailure(t *testing.T) {
	mgr, sessionID, projectDir, repositories := testWorkflowManager(t)
	ctx := context.Background()
	run, err := mgr.Starts.StartHuman(ctx, sessionID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1",
	})
	testutil.FailErr(t, "StartHuman", err)
	blueprintMgr, ok := mgr.Blueprints.Getter.(*blueprint.Manager)
	if !ok || blueprintMgr == nil {
		t.Fatal("expected the blueprint manager as the run manager's getter")
	}
	source, err := blueprintMgr.Get(ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "Get source", err)
	content := blueprint.ResetToDraftFrontmatter("# Retry\n\n## Goal\nkeep waiting plan\n")
	source, err = blueprintMgr.Update(ctx, run.ProjectID, source.Path, &content, nil)
	testutil.FailErr(t, "Update source", err)

	target, err := workflowblueprints.ResolveLaunchTarget(source.Path, "plan", mgr.Resolver.Overlay.List())
	testutil.FailErr(t, "ResolveLaunchTarget", err)

	sess2, err := repositories.Sessions.Create(ctx, api.CreateSessionRequest{
		ProjectID: run.ProjectID,
		Posture:   api.SessionPostureSpec,
	}, run.ProjectID)
	testutil.FailErr(t, "Create session", err)
	_, err = mgr.Ambient.StartAmbient(ctx, sess2.ID, "implement", "1.0.0")
	testutil.FailErr(t, "StartAmbient", err)

	_, seed, err := mgr.Blueprints.LaunchFromBlueprint(ctx, sess2.ID, source, target, blueprintMgr, projectDir, true)
	testutil.FailErr(t, "LaunchFromBlueprint defer", err)

	// Fail StartHuman after ResolvePlanForStart runs (stale expected revision on the ambient replacement).
	_, err = mgr.Starts.StartHuman(runstate.WithExpectedRevision(ctx, 999), sess2.ID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1",
	})
	if !errors.Is(err, runstate.ErrRevisionConflict) {
		t.Fatalf("first StartHuman err = %v, want ErrRevisionConflict", err)
	}

	// Retry must still bind the waiting plan rather than minting a fresh one.
	started, err := mgr.Starts.StartHuman(ctx, sess2.ID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1",
	})
	testutil.FailErr(t, "retry StartHuman", err)
	if started.BlueprintPath != seed.Path {
		t.Fatalf("retried start path = %q, want waiting seed %q", started.BlueprintPath, seed.Path)
	}
}
