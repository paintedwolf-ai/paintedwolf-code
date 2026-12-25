package workflow

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type unreadChats struct {
	Sessions SessionLookup
	err      error
}

func (s *unreadChats) Get(ctx context.Context, id string) (*api.Session, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.Sessions.Get(ctx, id)
}

// A document that cannot be read changes nothing that is recorded about its
// approval, and the approval goes through once it can be read.
func TestAnUnreadPlanKeepsItsRecordedReadiness(t *testing.T) {
	mgr, repositories, blueprintMgr, projectDir := testManagerWithRegistry(t)
	deps := registryDepsForTests(mgr, blueprintMgr, conditionstest.DependenciesWithEvidence())
	read := deps.BlueprintContent
	var unread error
	deps.BlueprintContent = func(ctx context.Context, dir, path string) (string, error) {
		if unread != nil {
			return "", unread
		}
		return read(ctx, dir, path)
	}
	reg, err := conditions.NewDefaultRegistry(deps)
	testutil.FailErr(t, "build conditions registry", err)
	mgr.SetConditionRegistry(reg)
	ctx := t.Context()
	run, err := startRun(ctx, mgr, "sess-1", "plan", "1.0.1")
	testutil.FailErr(t, "start run", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	run, err = advancePlanToApprovePhase(ctx, mgr, run)
	testutil.FailErr(t, "advance to approval", err)
	ready := func() bool {
		vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
		testutil.FailErr(t, "read recorded readiness", err)
		return conditions.DotPathTruthy(vars, "human_approval.ready")
	}
	if !ready() {
		t.Fatal("a valid plan is not ready for approval")
	}

	unread = errors.New("plan cannot be read")
	if err := mgr.Approvals.ValidatePlanApprovalReady(ctx, run.ProjectID, run.BlueprintPath, projectDir); !errors.Is(err, unread) || !ready() {
		t.Fatalf("readiness of an unread plan = %v, recorded %v", err, ready())
	}
	if _, err := mgr.Approvals.SyncHumanApproval(workflowCaller(t, repositories), run.ID, projectDir); !errors.Is(err, unread) || !ready() {
		t.Fatalf("approval of an unread plan = %v, recorded %v", err, ready())
	}
	unread = nil
	approved, err := mgr.Approvals.SyncHumanApproval(workflowCaller(t, repositories), run.ID, projectDir)
	testutil.FailErr(t, "approve once the plan can be read", err)
	if approved.CurrentPhase == run.CurrentPhase {
		t.Fatal("the approved run stayed in its phase")
	}
}

// The approval a child run inherits is unknown while its chat cannot be read.
func TestAnUnreadParentApprovalIsNotInvalid(t *testing.T) {
	mgr, _, _, _ := testManager(t)
	parentID := "parent"
	parent := &api.WorkflowRun{ID: parentID, SessionID: "sess-1", WorkflowID: "plan", WorkflowVersion: "1.0.1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "execute"}
	testutil.FailErr(t, "store parent", mgr.Store.State.CreateState(t.Context(), parent, "", nil))
	child := &api.WorkflowRun{ID: "child", SessionID: "sess-1", ParentRunID: &parentID, BlueprintPath: "plan.md"}
	sessions := &unreadChats{Sessions: mgr.Policy.Sessions, err: errors.New("store cannot be read")}
	mgr.Resolver.Sessions = sessions
	var unread *noticeerr.UnreadError
	if view, err := mgr.Approvals.InheritedApprovalSnapshot(t.Context(), child); view != nil || !errors.As(err, &unread) {
		t.Fatalf("approval of an unread parent = %+v, %v", view, err)
	}
	sessions.err = nil
	view, err := mgr.Approvals.InheritedApprovalSnapshot(t.Context(), child)
	testutil.FailErr(t, "read the parent's approval", err)
	if view == nil || view.Status != "invalid" {
		t.Fatalf("approval of an unapproved parent = %+v", view)
	}
}
