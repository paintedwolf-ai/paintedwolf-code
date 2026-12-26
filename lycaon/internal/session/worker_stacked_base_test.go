package session_test

import (
	"cmp"
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCatalogStackedBaseUsesValidatedState(t *testing.T) {
	sess := &api.Session{ID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(), AgentType: "coordinator", Posture: api.SessionPostureBuild}
	deps := workeradmission.WorkerCycleGuardDeps{Workers: workertest.NewQueue(t, 8, sess.ProjectID, sess.ID)}
	unreadable := errors.New("unreadable")
	for _, tc := range []struct {
		name      string
		status    api.WorkerMergeStatus
		session   string
		mode      api.TaskScopeMode
		missing   bool
		agent     string
		resultErr error
		jobErr    error
		code      policycode.Code
		reason    string
	}{
		{name: "profile rejected before base", agent: "path-explorer", missing: true, code: policycode.TaskScopeProfileReadOnly},
		{name: "pending", status: api.WorkerMergeStatusPending},
		{name: "applying", status: api.WorkerMergeStatusApplying},
		{name: "rebasing", status: api.WorkerMergeStatusRebasing},
		{name: "missing job", missing: true, code: policycode.OverlayBaseMissing},
		{name: "unknown result", resultErr: workerrecords.ErrResultNotFound, code: policycode.ResultHandleUnknown},
		{name: "closed", resultErr: workerrecords.ErrWorkerClosed, code: policycode.OverlayBaseMissing},
		{name: "other session", session: "other", code: policycode.OverlayBaseMissing, reason: "wrong_parent_session"},
		{name: "read", mode: api.TaskScopeModeRead, code: policycode.OverlayBaseMissing, reason: "base_is_read_scope"},
		{name: "running", code: policycode.OverlayBaseNotPending, reason: "base_still_running"},
		{name: "merged", status: api.WorkerMergeStatusMerged, code: policycode.OverlayBaseNotPending, reason: "already_promoted"},
		{name: "rejected", status: api.WorkerMergeStatusRejected, code: policycode.OverlayBaseNotPending, reason: "base_closed"},
		{name: "orphaned", status: api.WorkerMergeStatusOrphaned, code: policycode.OverlayBaseNotPending, reason: "base_closed"},
		{name: "aborted", status: api.WorkerMergeStatusAborted, code: policycode.OverlayBaseNotPending, reason: "base_closed"},
		{name: "result read failed", resultErr: unreadable},
		{name: "job read failed", jobErr: unreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := workeradmission.TaskIdentityResolver{
				Result: func(_ context.Context, actor workerrecords.Actor, handle string) (workerrecords.ResultRef, error) {
					if actor.SessionID != "parent" || actor.PrincipalID != "parent" || actor.Role != workerrecords.RoleCoordinator || handle != "result" {
						t.Fatalf("result lookup for %+v, handle %q", actor, handle)
					}
					return workerrecords.ResultRef{ResultID: handle, JobID: "job"}, tc.resultErr
				},
				ReadTask: func(_ context.Context, job string) (*api.WorkerTask, bool, error) {
					if tc.resultErr != nil || job != "job" {
						t.Fatalf("unexpected job lookup %q", job)
					}
					if tc.missing || tc.jobErr != nil {
						return nil, false, tc.jobErr
					}
					return &api.WorkerTask{
						ID: job, ParentSessionID: cmp.Or(tc.session, "parent"), MergeStatus: tc.status,
						Scope: &api.TaskScope{Mode: cmp.Or(tc.mode, api.TaskScopeModeWrite)},
					}, true, nil
				},
			}
			id, err := resolver.Resolve(t.Context(), "parent", map[string]any{
				"agent_type": cmp.Or(tc.agent, "implementer"),
				"scope":      map[string]any{"mode": "write", "base_overlay_id": "result"},
			})
			if tc.code == policycode.ResultHandleUnknown {
				if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != tc.code || reject.Data["overlay_id"] != "result" {
					t.Fatalf("unresolved handle = %v, want %s for result", err, tc.code)
				}
				return
			}
			if tc.jobErr != nil || errors.Is(tc.resultErr, unreadable) {
				if !errors.Is(err, unreadable) {
					t.Fatalf("failed read = %v, want %v", err, unreadable)
				}
				return
			}
			testutil.FailErr(t, "resolve base", err)
			gc := oartest.ToolCallContext("task", nil)
			testutil.FailErr(t, "observe task", workeradmission.ObserveTaskDispatch(t.Context(), deps, sess, id, gc))
			requireCatalogDecision(t, oar.AnchorCoordinatorPreInvoke, gc, tc.code.String())
			if gc.Workers.BaseOverlayID != "result" {
				t.Fatalf("guard named base %q, want result", gc.Workers.BaseOverlayID)
			}
			if tc.code == policycode.TaskScopeProfileReadOnly {
				return
			}
			scope, reject := id.JobScope("parent")
			if tc.code.IsZero() {
				if reject != nil || scope.BaseOverlayID != "job" || id.Scope.BaseOverlayID != "result" {
					t.Fatalf("queued scope %+v, request %+v, rejection %v", scope, id.Scope, reject)
				}
				return
			}
			if reject == nil || reject.Code != tc.code || reject.Data["base_overlay_id"] != "result" ||
				(tc.reason != "" && reject.Data["reason"] != tc.reason) {
				t.Fatalf("rejection = %+v, want %v (%s) for result", reject, tc.code, tc.reason)
			}
		})
	}
}
