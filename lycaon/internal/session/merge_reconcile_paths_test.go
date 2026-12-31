package session_test

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/grounding"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMergeReconcilePathsAllowCoordinatorWrite(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src", "main.go")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(filepath.Dir(src), 0o755))
	testutil.FailErr(t, "WriteFile", os.WriteFile(src, []byte("package main\n"), 0o644))

	profiles := []sandbox.ToolProfile{{
		ID:                   "coordinator",
		WriteGlobs:           []string{settingsoverlay.Rel("blueprints/**")},
		MergeReconcileWrites: true,
	}}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, profiles)

	mgr := session.NewHost(storetest.New(t, testdbseed.DefaultProjectID), session.Models{Client: nil, Provider: nil, Limits: settings.SessionLimits{}, Cost: nil}, nil)
	mgr.Promotion.SetMergeReconcilePaths("sess-1", "job", []sandbox.ReconcilePath{{Root: root, Rel: "src/main.go"}})
	task := &api.WorkerTask{ID: "job", ParentSessionID: "sess-1", MergeStatus: api.WorkerMergeStatusPending, ResultDisposition: api.WorkerResultOpen, WorkerRecordID: "writer"}
	var readErr error
	boundary.SetMergeReconcileAllowlister(promotionstate.ConflictWrites{Previews: mgr.Promotion, ReadTask: func(_ context.Context, id string) (*api.WorkerTask, bool, error) {
		return task, id == task.ID, readErr
	}})

	ctx := sandbox.WithSessionID(context.Background(), "sess-1")
	for _, status := range []api.WorkerMergeStatus{api.WorkerMergeStatusRebasing, api.WorkerMergeStatusPending} {
		task.MergeStatus = status
		if err := boundary.AssertWriteScope(ctx, root, "src/main.go", "coordinator"); err != nil {
			t.Fatalf("conflict of a %s result refused a write: %v", status, err)
		}
	}
	if err := boundary.AssertWriteScope(ctx, t.TempDir(), "src/main.go", "coordinator"); err == nil {
		t.Fatal("conflict allowed a write in another root")
	}
	pinned := sandbox.WithTurnWritePin(ctx, sandbox.TurnWritePin{RootPath: root, Globs: []string{"tests/**"}})
	if err := boundary.AssertWriteScope(pinned, root, "src/main.go", "coordinator"); err == nil {
		t.Fatal("conflict allowed a write outside the turn pin")
	}
	if err := boundary.AssertWriteScope(ctx, root, "src/other.go", "coordinator"); err == nil {
		t.Fatal("expected write outside reconcile set to fail")
	}
	readErr = errors.New("result lookup failed")
	if err := boundary.AssertWriteScope(ctx, root, "src/main.go", "coordinator"); !errors.Is(err, readErr) {
		t.Fatalf("unreadable result returned %v", err)
	}
	readErr = nil
	task.ResultDisposition = api.WorkerResultShelved
	if err := boundary.AssertWriteScope(ctx, root, "src/main.go", "coordinator"); err == nil {
		t.Fatal("a shelved result allowed a write")
	}
	task.ResultDisposition = api.WorkerResultOpen
	task.MergeStatus = api.WorkerMergeStatusMerged
	if err := boundary.AssertWriteScope(ctx, root, "src/main.go", "coordinator"); err == nil {
		t.Fatal("a landed result allowed a write")
	}
}

func TestMergeReconcilePathsNotRegisteredForInvestigateProductWrite(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src", "foo.go")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(filepath.Dir(src), 0o755))

	mgr := session.NewHost(storetest.New(t, testdbseed.DefaultProjectID), session.Models{Client: nil, Provider: nil, Limits: settings.SessionLimits{}, Cost: nil}, nil)
	if len(mgr.Promotion.Conflicts("sess-investigate", root, "src/foo.go")) != 0 {
		t.Fatal("investigate product path must not be reconcile-allowed without SetMergeReconcilePaths")
	}
}

// [OAR-EVAL-6] Catalog selection uses the producer's observed facts.
func requireCatalogDecision(t *testing.T, anchor string, gc *oar.GuardContext, code string) {
	t.Helper()
	result, err := sessionTestOARPipeline(t).EvaluateBlock(context.Background(), anchor, gc)
	testutil.FailErr(t, "evaluate stock catalog", err)
	got := ""
	if result != nil && result.Decision != nil && result.Decision.Effect == oarcore.EffectBlock {
		got = result.Decision.Code.String()
	}
	if got != code {
		t.Fatalf("catalog block = %q, want %q", got, code)
	}
}

func TestCatalogStackedBaseUsesValidatedState(t *testing.T) {
	sess := &api.Session{ID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(), AgentType: "coordinator", Posture: api.SessionPostureBuild}
	deps := workeradmission.WorkerCycleGuardDeps{Workers: workertest.NewTasks(t, 8, sess.ProjectID, sess.ID)}
	unreadable := errors.New("unreadable")
	for _, tc := range []struct {
		name        string
		status      api.WorkerMergeStatus
		disposition api.WorkerResultDisposition
		session     string
		mode        api.TaskScopeMode
		missing     bool
		agent       string
		resultErr   error
		jobErr      error
		code        policycode.Code
		reason      string
	}{
		{name: "profile rejected before base", agent: "path-explorer", missing: true, code: policycode.TaskScopeProfileReadOnly},
		{name: "pending", status: api.WorkerMergeStatusPending},
		{name: "applying", status: api.WorkerMergeStatusApplying},
		{name: "rebasing", status: api.WorkerMergeStatusRebasing},
		{name: "missing job", missing: true, code: policycode.OverlayBaseMissing},
		{name: "unknown result", resultErr: workerrecords.ErrResultNotFound, code: policycode.ResultHandleUnknown},
		{name: "other session", session: "other", code: policycode.OverlayBaseMissing, reason: "wrong_parent_session"},
		{name: "read", mode: api.TaskScopeModeRead, code: policycode.OverlayBaseMissing, reason: "base_is_read_scope"},
		{name: "running", code: policycode.OverlayBaseNotPending, reason: "base_still_running"},
		{name: "unknown state", status: "unknown", code: policycode.OverlayBaseNotPending},
		{name: "merged", status: api.WorkerMergeStatusMerged, code: policycode.OverlayBaseNotPending, reason: "already_promoted"},
		{name: "shelved", status: api.WorkerMergeStatusPending, disposition: api.WorkerResultShelved, code: policycode.OverlayBaseNotPending, reason: "base_closed"},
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
						ID: job, ResultHandle: "result", ResultDisposition: cmp.Or(tc.disposition, api.WorkerResultOpen), ParentSessionID: cmp.Or(tc.session, "parent"), MergeStatus: tc.status,
						Scope: &api.TaskScope{Mode: cmp.Or(tc.mode, api.TaskScopeModeWrite)},
					}, true, nil
				},
			}
			id, err := resolver.Resolve(t.Context(), "parent", map[string]any{
				"agent_type": cmp.Or(tc.agent, "implementer"),
				"brief":      map[string]any{"goal": "Build on the result", "done_when": []string{"The change builds"}},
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

func TestCatalogReadCapacityDoesNotMeanWorkersIdle(t *testing.T) {
	ctx := context.Background()
	q, qReads := workertest.NewQueue(t, 8, testdbseed.DefaultProjectID, "catalog-cap-parent")
	sess := &api.Session{ID: "catalog-cap-parent", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(), AgentType: "coordinator", Posture: api.SessionPostureBuild}
	_, err := q.Enqueue(ctx, api.WorkerTask{ParentSessionID: sess.ID, ProjectID: sess.ProjectID, WorkspacePath: sess.WorkspacePath, AgentType: "path-explorer", Prompt: "fixture", Brief: "fixture", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}})
	testutil.FailErr(t, "enqueue read worker", err)
	for _, cap := range []int{1, 2} {
		gc := observeTaskInFlight(t, ctx, workeradmission.WorkerCycleGuardDeps{Workers: qReads, Limits: func(context.Context, string) (workflowfacts.ParallelTaskLimits, error) {
			return workflowfacts.ParallelTaskLimits{Read: cap}, nil
		}}, sess, map[string]any{"agent_type": "path-explorer", "scope": map[string]any{"mode": "read"}})
		if gc.Workers.WorkersIdle || gc.Workers.ActiveReadCount != 1 || gc.Workers.ActiveWriteCount != 0 {
			t.Fatalf("roster facts: idle=%v read=%d write=%d", gc.Workers.WorkersIdle, gc.Workers.ActiveReadCount, gc.Workers.ActiveWriteCount)
		}
		code := ""
		if cap == 1 {
			code = policycode.CoordinatorWorkerInFlight.String()
		}
		requireCatalogDecision(t, oar.AnchorCoordinatorPreInvoke, gc, code)
	}
}

func TestCatalogGroundingVerdictsDoNotOverlap(t *testing.T) {
	// closeoutCause renders a closeout refusal for a worker of that name.
	closeoutCause := func(t *testing.T, code, gapFact, worker string) string {
		t.Helper()
		gc := oar.NewGuardContext()
		grounding.ObserveVerdict(gc, grounding.GroundingVerdict{Code: code, LegID: "fixture-leg"})
		gc.PutRejectData(code, map[string]any{"grounding_verdict": code, "leg_id": "fixture-leg", "worker": worker, gapFact: true})
		result, err := sessionTestOARPipeline(t).EvaluateBlock(t.Context(), oar.AnchorCoordinatorCloseoutCheck, gc)
		testutil.FailErr(t, "evaluate grounding refusal", err)
		if result.Decision == nil || result.Decision.Code.String() != code || result.Decision.Effect != oarcore.EffectBlock || result.Decision.Copy == nil {
			t.Fatalf("closeout decision = %+v", result.Decision)
		}
		return result.Decision.Copy["cause"]
	}
	gapFacts := map[string]string{"COORDINATOR_UNGROUNDED_CLAIM": "closeout_round_incomplete", "COORDINATOR_CRITERIA_UNMET": "closeout_unstarted"}
	for _, code := range []string{"COORDINATOR_UNGROUNDED_CLAIM", "COORDINATOR_CRITERIA_UNMET", "COORDINATOR_GROUNDING_ESCALATED"} {
		t.Run(code, func(t *testing.T) {
			if code == "COORDINATOR_GROUNDING_ESCALATED" {
				gc := oar.NewGuardContext()
				grounding.ObserveVerdict(gc, grounding.GroundingVerdict{Code: code, LegID: "fixture-leg"})
				result, err := sessionTestOARPipeline(t).EvaluateBlock(t.Context(), oar.AnchorCoordinatorPostTurn, gc)
				testutil.FailErr(t, "evaluate escalation notice", err)
				if result.Decision == nil || result.Decision.Effect != oarcore.EffectNudge || result.Decision.Code.String() != code {
					t.Fatalf("post-turn advisory = %+v", result.Decision)
				}
			} else {
				// A worker name is data: one that looks like a template
				// renders as written.
				const plain, templated = "fixture-worker", "{{ receipt }} — résumé"
				want := strings.ReplaceAll(closeoutCause(t, code, gapFacts[code], plain), plain, templated)
				if got := closeoutCause(t, code, gapFacts[code], templated); got == "" || got != want {
					t.Fatalf("cause = %q, want the worker name as written: %q", got, want)
				}
			}
		})
	}
}

func TestOverlayChangedPathsHonorsCallerCancellation(t *testing.T) {
	root := t.TempDir()
	baseline := testbaseline.Capture(t, "root", root)
	testbaseline.RecordBranch(t, "root", root, root)
	testutil.FailErr(t, "write change", os.WriteFile(filepath.Join(root, "changed.go"), []byte("changed\n"), 0o600))
	task := &api.WorkerTask{
		WorkerFolders: testbaseline.Folders(t, root), WorkspaceBaselinePath: baseline,
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
	}
	if paths, err := session.InspectOverlayChanges(t.Context(), task, nil, ""); err != nil || len(paths) != 1 {
		t.Fatalf("live inspection paths=%v err=%v", paths, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if paths, err := session.InspectOverlayChanges(ctx, task, nil, ""); !errors.Is(err, context.Canceled) || len(paths) != 0 {
		t.Fatalf("canceled inspection paths=%v err=%v", paths, err)
	}
	if _, err := session.OverlaySourceProofWithWorkspaces(ctx, nil, task, nil, nil, "", workercompletion.SourceRevision{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled inspection error = %v", err)
	}
	if !session.OverlayAwaitingPromote(ctx, task) {
		t.Fatal("canceled inspection treated unresolved work as clean")
	}
}

func TestOverlayChangedPathsIncludesChangesOutsideSuggestedScope(t *testing.T) {
	primary := t.TempDir()
	overlay := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-a")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(overlay, 0o755))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(overlay, "a.go"), []byte("branch\n"), 0o644))
	testutil.FailErr(t, "WriteFile extra", os.WriteFile(filepath.Join(overlay, "b.go"), []byte("extra\n"), 0o644))

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"a.go"}}
	baseline := testbaseline.Capture(t, "root", primary)
	testbaseline.RecordBranch(t, "root", primary, overlay)

	task := &api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary,
		WorkerFolders:         testbaseline.Folders(t, overlay),
		Scope:                 &scope,
		WorkspaceBaselinePath: baseline,
	}

	paths, inspectErr := session.InspectOverlayChanges(t.Context(), task, nil, "")
	testutil.FailErr(t, "inspect changes", inspectErr)
	if len(paths) != 2 || paths[0] != "a.go" || paths[1] != "b.go" {
		t.Fatalf("InspectOverlayChanges = %v want [a.go b.go]", paths)
	}
	if !session.OverlayAwaitingPromote(t.Context(), task) {
		t.Fatal("expected overlay awaiting promote")
	}
}

func TestOverlayAwaitingPromoteWithAbsolutePathSuggestion(t *testing.T) {
	primary := t.TempDir()
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(primary, "index.html"), []byte("v1"), 0o644))

	overlay := t.TempDir()
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(overlay, "index.html"), []byte("v2-rewritten"), 0o644))
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(filepath.Join(overlay, "src"), 0o755))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(overlay, "src", "game.js"), []byte("game"), 0o644))

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{primary}}
	baseline := testbaseline.Capture(t, "root", primary)
	testbaseline.RecordBranch(t, "root", primary, overlay)
	if len(baseline) == 0 {
		t.Fatalf("baseline = %+v", baseline)
	}

	task := &api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary,
		WorkerFolders:         testbaseline.Folders(t, overlay),
		Scope:                 &scope,
		WorkspaceBaselinePath: baseline,
	}
	if !session.OverlayAwaitingPromote(t.Context(), task) {
		t.Fatal("whole-repo absolute scope overlay must await promote, not abort")
	}
	paths, inspectErr := session.InspectOverlayChanges(t.Context(), task, nil, "")
	testutil.FailErr(t, "inspect changes", inspectErr)
	if len(paths) != 2 {
		t.Fatalf("changed = %v want index.html + src/game.js", paths)
	}
}

func TestOverlayAwaitingPromoteFalseWithoutDiff(t *testing.T) {
	primary := t.TempDir()
	overlay := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-b")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(overlay, 0o755))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(overlay, "a.go"), []byte("same\n"), 0o644))

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"a.go"}}
	baseline := testbaseline.Capture(t, "root", overlay)
	testbaseline.RecordBranch(t, "root", primary, overlay)

	task := &api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary,
		WorkerFolders:         testbaseline.Folders(t, overlay),
		Scope:                 &scope,
		WorkspaceBaselinePath: baseline,
	}
	if session.OverlayAwaitingPromote(t.Context(), task) {
		t.Fatal("expected no promote when overlay matches baseline")
	}
}

func TestOverlayWorkspaceAvailableRejectsSymlinkRoot(t *testing.T) {
	branch := filepath.Join(t.TempDir(), "branch")
	if err := os.Symlink(t.TempDir(), branch); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if session.OverlayWorkspaceAvailable(&api.WorkerTask{WorkerFolders: testbaseline.Folders(t, branch)}) {
		t.Fatal("OverlayWorkspaceAvailable accepted a symlink root")
	}
}

func TestOverlayAwaitingPromoteFalseWithoutChanges(t *testing.T) {
	primary := t.TempDir()
	overlay := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-absent")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(overlay, 0o755))

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"test-chess.js"}}
	baseline := testbaseline.Capture(t, "root", primary)
	testbaseline.RecordBranch(t, "root", primary, overlay)

	task := &api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary,
		WorkerFolders:         testbaseline.Folders(t, overlay),
		Scope:                 &scope,
		WorkspaceBaselinePath: baseline,
	}
	if session.OverlayAwaitingPromote(t.Context(), task) {
		t.Fatal("expected no promote without changes")
	}
	proof, err := session.OverlaySourceProofWithWorkspaces(t.Context(), nil, task, nil, nil, "", workercompletion.SourceRevision{})
	testutil.FailErr(t, "inspect unchanged overlay", err)
	if status, _, refs := workercompletion.SourceEvidenceView(proof); proof.Changed != nil || proof.WorkspaceDirty || status != workercompletion.EvidenceStatusSatisfied || len(refs) != 0 {
		t.Fatalf("unchanged overlay has unexpected evidence: %+v %s %v", proof, status, refs)
	}
}

func TestOverlayAwaitingPromoteFalseWhenWorkspaceGone(t *testing.T) {
	primary := t.TempDir()
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"a.go"}}
	baseline := testbaseline.Capture(t, "root", primary)

	task := &api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary,
		WorkerFolders:         testbaseline.Folders(t, filepath.Join(primary, settingsoverlay.DirName(), "overlays", "gone")),
		Scope:                 &scope,
		WorkspaceBaselinePath: baseline,
	}
	if session.OverlayAwaitingPromote(t.Context(), task) {
		t.Fatal("expected false when branch directory is missing")
	}
	if _, err := session.OverlaySourceProofWithWorkspaces(t.Context(), nil, task, nil, nil, "", workercompletion.SourceRevision{}); err == nil {
		t.Fatal("missing overlay was treated as unchanged")
	}
}

func TestResolveWorkerSummaryStatus(t *testing.T) {
	primary := t.TempDir()
	overlay := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-c")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(overlay, 0o755))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(overlay, "a.go"), []byte("new\n"), 0o644))

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"a.go"}}
	baseline := testbaseline.Capture(t, "root", primary)
	testbaseline.RecordBranch(t, "root", primary, overlay)

	task := &api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary,
		WorkerFolders:         testbaseline.Folders(t, overlay),
		Scope:                 &scope,
		WorkspaceBaselinePath: baseline,
	}
	got := session.ResolveWorkerSummaryStatus(t.Context(), api.WorkerSummaryStatusComplete, task)
	if got != api.WorkerSummaryStatusOpen {
		t.Fatalf("eligible complete status on changed branch = %q, want open", got)
	}
	got = session.ResolveWorkerSummaryStatus(t.Context(), api.WorkerSummaryStatusPartial, task)
	if got != api.WorkerSummaryStatusPartial {
		t.Fatalf("partial status on changed branch = %q, want partial preserved", got)
	}
	// Once the branch has no unpromoted changes, complete remains complete.
	cleanOverlay := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-clean")
	testutil.FailErr(t, "MkdirAll clean overlay", os.MkdirAll(cleanOverlay, 0o755))
	testbaseline.RecordBranch(t, "root", primary, cleanOverlay)
	cleanTask := &api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary,
		WorkerFolders:         testbaseline.Folders(t, cleanOverlay),
		Scope:                 &scope,
		WorkspaceBaselinePath: baseline,
	}
	got = session.ResolveWorkerSummaryStatus(t.Context(), api.WorkerSummaryStatusComplete, cleanTask)
	if got != api.WorkerSummaryStatusComplete {
		t.Fatalf("complete status on resolved branch = %q, want complete", got)
	}
}
