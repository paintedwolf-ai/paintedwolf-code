package workflow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/plantasks"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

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

func newApprovalDigestFixture(t *testing.T) (*RunManager, *sessionstore.Repositories, *api.WorkflowRun, string, string) {
	t.Helper()
	mgr, repositories, blueprintMgr, projectDir := testManagerWithRegistry(t)
	ctx := t.Context()

	run, err := startRun(ctx, mgr, "sess-1", "plan", "1.0.1")
	testutil.FailErr(t, "startRun", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	run, err = advancePlanToApprovePhase(ctx, mgr, run)
	testutil.FailErr(t, "advancePlanToApprovePhase", err)
	if run.CurrentPhase != "approve" {
		t.Fatalf("phase = %q, want approve", run.CurrentPhase)
	}
	planFile := filepath.Join(projectDir, filepath.FromSlash(run.BlueprintPath))
	return mgr, repositories, run, projectDir, planFile
}

func TestApprovePlanRejectsWhenFileChangesBetweenReads(t *testing.T) {
	ctx := t.Context()
	mgr, repositories, run, projectDir, planFile := newApprovalDigestFixture(t)
	initialBytes, err := os.ReadFile(planFile)
	testutil.FailErr(t, "read initial plan", err)
	reviewedDigest := workflowdef.HashBlueprintContent(string(initialBytes))
	modifiedContent := string(initialBytes) + "\n## Unreviewed change\n"

	// Replace the file on disk right after ApprovePlan's first Getter.Get read,
	// without changing the run revision.
	mgr.Approvals.Getter = &mutatingBlueprintGetter{
		Getter: mgr.Approvals.Getter,
		onGet: func() {
			testutil.FailErr(t, "replace plan file between reads", os.WriteFile(planFile, []byte(modifiedContent), 0o644))
		},
	}

	callerCtx := workflowCaller(t, repositories)
	_, err = mgr.Approvals.ApprovePlan(callerCtx, run.ProjectID, run.BlueprintPath, projectDir, run.ID, run.Revision, reviewedDigest)
	if !errors.Is(err, runstate.ErrBlueprintApprovalConflict) {
		t.Fatalf("ApprovePlan err = %v, want ErrBlueprintApprovalConflict", err)
	}

	got, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload run after conflict", err)
	if got.CurrentPhase != "approve" || got.Status != api.WorkflowRunStatusRunning || got.Revision != run.Revision {
		t.Fatalf("run after conflict = (%q, %q, rev %d), want (approve, running, rev %d)", got.CurrentPhase, got.Status, got.Revision, run.Revision)
	}
	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "get vars after conflict", err)
	if conditions.DotPathTruthy(vars, "human_approval.issued") {
		t.Fatal("human_approval.issued must remain false after digest conflict")
	}
	if hash, _ := runstate.DotPathString(vars, "human_approval.blueprint_hash"); hash != "" {
		t.Fatalf("human_approval.blueprint_hash = %q, want empty", hash)
	}

	// Empty digest is also rejected directly by SyncHumanApproval.
	if _, err := mgr.Approvals.SyncHumanApproval(callerCtx, run.ID, projectDir, ""); !errors.Is(err, runstate.ErrBlueprintApprovalConflict) {
		t.Fatalf("SyncHumanApproval empty digest err = %v, want ErrBlueprintApprovalConflict", err)
	}
}

func TestApprovePlanPlainApprovalAndReplay(t *testing.T) {
	mgr, repositories, run, projectDir, planFile := newApprovalDigestFixture(t)
	initialBytes, err := os.ReadFile(planFile)
	testutil.FailErr(t, "read initial plan", err)
	reviewedDigest := workflowdef.HashBlueprintContent(string(initialBytes))
	if reviewedDigest != workflowdef.HashBlueprintContent(conditionstest.PlanStub) && reviewedDigest == "" {
		t.Fatal("expected non-empty plan digest")
	}

	var canceledSessions []string
	var cancelCalls int
	mgr.Approvals.CaptureTurnForContinuation = func(sessionID string) func() {
		canceledSessions = append(canceledSessions, sessionID)
		return func() { cancelCalls++ }
	}

	callerCtx := workflowCaller(t, repositories)
	approved, err := mgr.Approvals.ApprovePlan(callerCtx, run.ProjectID, run.BlueprintPath, projectDir, run.ID, run.Revision, reviewedDigest)
	testutil.FailErr(t, "ApprovePlan", err)
	if approved.CurrentPhase != "execute" {
		t.Fatalf("approved run phase = %q, want execute", approved.CurrentPhase)
	}
	if len(canceledSessions) != 1 || canceledSessions[0] != run.SessionID || cancelCalls != 1 {
		t.Fatalf("preceding turn cancellation = sessions %v calls %d, want [%s] and 1", canceledSessions, cancelCalls, run.SessionID)
	}

	// Replay with the same reviewed revision and digest returns cleanly without advancing again.
	replayed, err := mgr.Approvals.ApprovePlan(callerCtx, run.ProjectID, run.BlueprintPath, projectDir, run.ID, run.Revision, reviewedDigest)
	testutil.FailErr(t, "ApprovePlan replay", err)
	if replayed.ID != approved.ID || replayed.CurrentPhase != "execute" || replayed.Revision != approved.Revision {
		t.Fatalf("replayed run = (%q, rev %d), want (execute, rev %d)", replayed.CurrentPhase, replayed.Revision, approved.Revision)
	}
	if cancelCalls != 1 {
		t.Fatalf("replay re-invoked preceding turn cancellation: calls = %d, want 1", cancelCalls)
	}
}

func TestApprovePlanRefusesInvalidTasksWithGraphReason(t *testing.T) {
	ctx := t.Context()
	mgr, repositories, run, projectDir, planFile := newApprovalDigestFixture(t)
	brokenPlan := "# Broken plan\n\n## Goal\n\nHas a dependency cycle.\n\n<!-- lycaon:tasks " +
		`[{"id":"a","title":"A","files":["a.go"],"depends_on":["b"]},{"id":"b","title":"B","files":["b.go"],"depends_on":["a"]}]` +
		" -->\n"
	testutil.FailErr(t, "write broken plan", os.WriteFile(planFile, []byte(brokenPlan), 0o644))
	reviewedDigest := workflowdef.HashBlueprintContent(brokenPlan)

	callerCtx := workflowCaller(t, repositories)
	_, err := mgr.Approvals.ApprovePlan(callerCtx, run.ProjectID, run.BlueprintPath, projectDir, run.ID, run.Revision, reviewedDigest)
	if err == nil {
		t.Fatal("ApprovePlan err = nil, want tasks GraphError")
	}
	if errors.Is(err, runstate.ErrHumanApprovalNotReady) {
		t.Fatalf("ApprovePlan err = %v, must return tasks reason rather than ErrHumanApprovalNotReady", err)
	}
	var graphErr *plantasks.GraphError
	if !errors.As(err, &graphErr) {
		t.Fatalf("ApprovePlan err = %T (%v), want *plantasks.GraphError", err, err)
	}
	if graphErr.Reason != "dependency_cycle" {
		t.Fatalf("graphErr.Reason = %q, want dependency_cycle", graphErr.Reason)
	}
	if graphErr.Message() == "" {
		t.Fatal("graphErr.Message() = empty, want human-readable tasks refusal reason")
	}

	got, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload run after refused tasks", err)
	if got.CurrentPhase != "approve" || got.Revision != run.Revision {
		t.Fatalf("run after refused tasks = (%q, rev %d), want (approve, rev %d)", got.CurrentPhase, got.Revision, run.Revision)
	}
}
