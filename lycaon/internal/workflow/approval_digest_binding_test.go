package workflow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type diskBlueprintGetter struct {
	dir string
}

func (g diskBlueprintGetter) Get(_ context.Context, _, path string) (*api.Blueprint, error) {
	raw, err := os.ReadFile(filepath.Join(g.dir, filepath.FromSlash(path)))
	if err != nil {
		return nil, err
	}
	return &api.Blueprint{Path: path, Content: string(raw)}, nil
}

type mutatingBlueprintGetter struct {
	workflowblueprintfiles.Getter
	onGet func()
	fired bool
}

func (g *mutatingBlueprintGetter) Get(ctx context.Context, projectID, path string) (*api.Blueprint, error) {
	bp, err := g.Getter.Get(ctx, projectID, path)
	if err == nil && !g.fired && g.onGet != nil {
		g.fired = true
		g.onGet()
	}
	return bp, err
}

func newApprovalDigestFixture(t *testing.T) (*childBindingFixture, *api.WorkflowRun, string) {
	t.Helper()
	ctx := t.Context()
	manifest := workflowdef.Manifest{
		ID:       "plan-digest-bind",
		Version:  "1.0.0",
		Name:     "Plan Digest Bind",
		Phases:   []string{"approve", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		Blueprint: &workflowdef.BlueprintDef{
			Path: ".paintedwolf/plans/digest-bind.md",
		},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "approve",
				ActivityLabel: "Approve",
				HumanApproval: &workflowdef.HumanApprovalConfig{},
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"human_approval"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, manifest)
	planFile := filepath.Join(f.dir, filepath.FromSlash(manifest.Blueprint.Path))
	testutil.FailErr(t, "mkdir plan dir", os.MkdirAll(filepath.Dir(planFile), 0o755))
	testutil.FailErr(t, "write initial plan", os.WriteFile(planFile, []byte(conditionstest.PlanStub), 0o644))

	f.mgr.Approvals.Getter = diskBlueprintGetter{dir: f.dir}
	f.mgr.Blueprints.Getter = f.mgr.Approvals.Getter

	run := &api.WorkflowRun{
		ID:              "run-approval-digest",
		SessionID:       f.sess.ID,
		ProjectID:       f.sess.ProjectID,
		WorkflowID:      manifest.ID,
		WorkflowVersion: manifest.Version,
		Status:          api.WorkflowRunStatusRunning,
		CurrentPhase:    "approve",
		BlueprintPath:   manifest.Blueprint.Path,
	}
	testutil.FailErr(t, "create approval run", f.wfStore.State.CreateState(ctx, run, f.dir, nil))
	return f, run, planFile
}

func TestApprovePlanRejectsWhenFileChangesBetweenReads(t *testing.T) {
	ctx := t.Context()
	f, run, planFile := newApprovalDigestFixture(t)
	reviewedDigest := workflowdef.HashBlueprintContent(conditionstest.PlanStub)
	modifiedContent := conditionstest.PlanStub + "\n## Unreviewed change\n"

	// Replace the file on disk right after ApprovePlan's first Getter.Get read,
	// without changing the run revision.
	f.mgr.Approvals.Getter = &mutatingBlueprintGetter{
		Getter: f.mgr.Approvals.Getter,
		onGet: func() {
			testutil.FailErr(t, "replace plan file between reads", os.WriteFile(planFile, []byte(modifiedContent), 0o644))
		},
	}

	callerCtx := workflowCaller(t, f.sessStore)
	_, err := f.mgr.Approvals.ApprovePlan(callerCtx, run.ProjectID, run.BlueprintPath, f.dir, run.ID, run.Revision, reviewedDigest)
	if !errors.Is(err, runstate.ErrBlueprintApprovalConflict) {
		t.Fatalf("ApprovePlan err = %v, want ErrBlueprintApprovalConflict", err)
	}

	got, err := f.wfStore.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload run after conflict", err)
	if got.CurrentPhase != "approve" || got.Status != api.WorkflowRunStatusRunning || got.Revision != run.Revision {
		t.Fatalf("run after conflict = (%q, %q, rev %d), want (approve, running, rev %d)", got.CurrentPhase, got.Status, got.Revision, run.Revision)
	}
	vars, err := f.wfStore.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "get vars after conflict", err)
	if conditions.DotPathTruthy(vars, "human_approval.issued") {
		t.Fatal("human_approval.issued must remain false after digest conflict")
	}
	if hash, _ := runstate.DotPathString(vars, "human_approval.blueprint_hash"); hash != "" {
		t.Fatalf("human_approval.blueprint_hash = %q, want empty", hash)
	}

	// Empty digest is also rejected directly by SyncHumanApproval.
	if _, err := f.mgr.Approvals.SyncHumanApproval(ctx, run.ID, f.dir, ""); !errors.Is(err, runstate.ErrBlueprintApprovalConflict) {
		t.Fatalf("SyncHumanApproval empty digest err = %v, want ErrBlueprintApprovalConflict", err)
	}
}

func TestApprovePlanPlainApprovalAndReplay(t *testing.T) {
	f, run, _ := newApprovalDigestFixture(t)
	reviewedDigest := workflowdef.HashBlueprintContent(conditionstest.PlanStub)

	callerCtx := workflowCaller(t, f.sessStore)
	approved, err := f.mgr.Approvals.ApprovePlan(callerCtx, run.ProjectID, run.BlueprintPath, f.dir, run.ID, run.Revision, reviewedDigest)
	testutil.FailErr(t, "ApprovePlan", err)
	if approved.CurrentPhase != "done" || approved.Status != api.WorkflowRunStatusComplete {
		t.Fatalf("approved run = (%q, %q), want (done, complete)", approved.CurrentPhase, approved.Status)
	}

	// Replay with the same reviewed revision and digest returns cleanly without error.
	replayed, err := f.mgr.Approvals.ApprovePlan(callerCtx, run.ProjectID, run.BlueprintPath, f.dir, run.ID, run.Revision, reviewedDigest)
	testutil.FailErr(t, "ApprovePlan replay", err)
	if replayed.ID != approved.ID || replayed.CurrentPhase != "done" || replayed.Revision != approved.Revision {
		t.Fatalf("replayed run = (%q, rev %d), want (done, rev %d)", replayed.CurrentPhase, replayed.Revision, approved.Revision)
	}
}
