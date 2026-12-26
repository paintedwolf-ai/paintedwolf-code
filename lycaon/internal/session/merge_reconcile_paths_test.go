package session_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/grounding"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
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
	mgr.Promotion.SetMergeReconcilePaths("sess-1", []string{"src/main.go"})
	boundary.SetMergeReconcileAllowlister(mgr.Promotion)

	ctx := sandbox.WithSessionID(context.Background(), "sess-1")
	if err := boundary.AssertWriteScope(ctx, root, "src/main.go", "coordinator"); err != nil {
		t.Fatalf("expected reconcile write allowed: %v", err)
	}
	if err := boundary.AssertWriteScope(ctx, root, "src/other.go", "coordinator"); err == nil {
		t.Fatal("expected write outside reconcile set to fail")
	}
}

func TestMergeReconcilePathsNotRegisteredForInvestigateProductWrite(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src", "foo.go")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(filepath.Dir(src), 0o755))

	mgr := session.NewHost(storetest.New(t, testdbseed.DefaultProjectID), session.Models{Client: nil, Provider: nil, Limits: settings.SessionLimits{}, Cost: nil}, nil)
	if mgr.Promotion.Allowed("sess-investigate", "src/foo.go") {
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
	ctx := context.Background()
	q, qReads := workertest.NewQueue(t, 8, testdbseed.DefaultProjectID, "catalog-stacked-parent")
	sess := &api.Session{ID: "catalog-stacked-parent", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(), AgentType: "coordinator", Posture: api.SessionPostureBuild}
	job, err := q.Enqueue(ctx, api.WorkerTask{ParentSessionID: sess.ID, ProjectID: sess.ProjectID, WorkspacePath: sess.WorkspacePath, AgentType: "implementer", Prompt: "fixture", Brief: "fixture", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}})
	testutil.FailErr(t, "enqueue base", err)
	running, err := q.Enqueue(ctx, api.WorkerTask{ParentSessionID: sess.ID, ProjectID: sess.ProjectID, WorkspacePath: sess.WorkspacePath, AgentType: "implementer", Prompt: "fixture", Brief: "fixture", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}})
	testutil.FailErr(t, "enqueue running base", err)
	for _, tc := range []struct{ name, base, agent, mode, code string }{
		{"valid", job, "implementer", "write", ""},
		{"running", running, "implementer", "write", policycode.OverlayBaseNotPending.String()},
		{"missing", "absent", "implementer", "write", policycode.OverlayBaseMissing.String()},
		{"scope rejected before base lookup", "absent", "path-explorer", "write", policycode.TaskScopeProfileReadOnly.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gc := observeTaskInFlight(t, ctx, workeradmission.WorkerCycleGuardDeps{Workers: finishedBase{qReads, job}}, sess, map[string]any{"agent_type": tc.agent, "scope": map[string]any{"mode": tc.mode, "base_overlay_id": tc.base}})
			requireCatalogDecision(t, oar.AnchorCoordinatorPreInvoke, gc, tc.code)
		})
	}
}

// finishedBase reports one queued worker as finished and awaiting promotion.
type finishedBase struct {
	*worker.TaskReads
	id string
}

func (f finishedBase) Get(id string) (*api.WorkerTask, bool) {
	task, ok := f.TaskReads.Get(id)
	if ok && task != nil && id == f.id {
		finished := *task
		finished.MergeStatus = api.WorkerMergeStatusPending
		return &finished, true
	}
	return task, ok
}

func TestCatalogReadCapacityDoesNotMeanWorkersIdle(t *testing.T) {
	ctx := context.Background()
	q, qReads := workertest.NewQueue(t, 8, testdbseed.DefaultProjectID, "catalog-cap-parent")
	sess := &api.Session{ID: "catalog-cap-parent", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(), AgentType: "coordinator", Posture: api.SessionPostureBuild}
	_, err := q.Enqueue(ctx, api.WorkerTask{ParentSessionID: sess.ID, ProjectID: sess.ProjectID, WorkspacePath: sess.WorkspacePath, AgentType: "path-explorer", Prompt: "fixture", Brief: "fixture", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}})
	testutil.FailErr(t, "enqueue read worker", err)
	for _, cap := range []int{1, 2} {
		gc := observeTaskInFlight(t, ctx, workeradmission.WorkerCycleGuardDeps{Workers: qReads, MaxReadWorkers: func(context.Context, string) int { return cap }}, sess, map[string]any{"agent_type": "path-explorer", "scope": map[string]any{"mode": "read"}})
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
		WorkspaceRoot: root, WorkspaceBaselinePath: baseline,
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
	}
	if paths := session.OverlayWorkspaceChangedPaths(t.Context(), task, nil, ""); len(paths) != 1 {
		t.Fatalf("live inspection paths=%v", paths)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if paths := session.OverlayWorkspaceChangedPaths(ctx, task, nil, ""); len(paths) != 0 {
		t.Fatalf("canceled inspection continued: %v", paths)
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
		WorkspaceRoot:         overlay,
		Scope:                 &scope,
		WorkspaceBaselinePath: baseline,
	}

	paths := session.OverlayWorkspaceChangedPaths(t.Context(), task, nil, "")
	if len(paths) != 2 || paths[0] != "a.go" || paths[1] != "b.go" {
		t.Fatalf("OverlayWorkspaceChangedPaths = %v want [a.go b.go]", paths)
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
		WorkspaceRoot:         overlay,
		Scope:                 &scope,
		WorkspaceBaselinePath: baseline,
	}
	if !session.OverlayAwaitingPromote(t.Context(), task) {
		t.Fatal("whole-repo absolute scope overlay must await promote, not abort")
	}
	paths := session.OverlayWorkspaceChangedPaths(t.Context(), task, nil, "")
	if len(paths) != 2 {
		t.Fatalf("changed = %v want index.html + src/game.js", paths)
	}
}

func TestOverlayDivergencePathsSafetyNet(t *testing.T) {
	primary := t.TempDir()
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(primary, "index.html"), []byte("v1"), 0o644))

	overlay := t.TempDir()
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(overlay, "index.html"), []byte("v2-rewritten"), 0o644))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(overlay, "extra.js"), []byte("new"), 0o644))

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"untouched.txt"}}
	task := &api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary,
		WorkspaceRoot: overlay,
		Scope:         &scope,
	}
	div, err := session.OverlayWorkspaceDivergencePaths(t.Context(), task, nil)
	testutil.FailErr(t, "compare with the project", err)
	if len(div) != 2 {
		t.Fatalf("divergence = %v want index.html + extra.js", div)
	}
}

// Whatever part of the worker's tree or the project cannot be read, comparing
// them fails. It never answers that nothing changed.
func TestAComparisonFailsWhenAnyPartOfItCannotBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a folder without permissions")
	}
	for _, rootCount := range []int{1, 2} {
		for _, projectHasFiles := range []bool{true, false} {
			for _, unreadable := range []string{"nothing", "worker", "project"} {
				t.Run(fmt.Sprintf("roots=%d/project files=%v/unreadable %s", rootCount, projectHasFiles, unreadable), func(t *testing.T) {
					overlay := t.TempDir()
					var roots []projectroot.RootRef
					var project, worker string
					for i := range rootCount {
						root := projectroot.RootRef{ID: fmt.Sprintf("root-%d", i), Label: fmt.Sprintf("root%d", i), Path: t.TempDir(), IsPrimary: i == 0}
						roots = append(roots, root)
						project, worker = root.Path, overlay
						if rootCount > 1 {
							dir, err := projectroot.BranchDirForID(root.ID)
							testutil.FailErr(t, "branch folder", err)
							worker = filepath.Join(overlay, dir)
						}
						testutil.FailErr(t, "make the worker's root", os.MkdirAll(filepath.Join(worker, "kept"), 0o755))
						testutil.FailErr(t, "make the project's folder", os.MkdirAll(filepath.Join(project, "kept"), 0o755))
						if projectHasFiles {
							testutil.FailErr(t, "write the project", os.WriteFile(filepath.Join(project, "kept", "old.txt"), []byte("old"), 0o644))
						}
					}
					testutil.FailErr(t, "write the worker's change", os.WriteFile(filepath.Join(worker, "kept", "new.txt"), []byte("new"), 0o644))
					if closed, ok := map[string]string{"worker": worker, "project": project}[unreadable]; ok {
						closed = filepath.Join(closed, "kept")
						testutil.FailErr(t, "close "+closed, os.Chmod(closed, 0))
						t.Cleanup(func() { _ = os.Chmod(closed, 0o755) })
					}
					task := &api.WorkerTask{
						ProjectID: testdbseed.DefaultProjectID, WorkspacePath: roots[0].Path, WorkspaceRoot: overlay,
						Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
					}
					changed, err := session.OverlayWorkspaceDivergencePaths(t.Context(), task, roots)
					if unreadable == "nothing" {
						if err != nil || !slices.ContainsFunc(changed, func(path string) bool { return strings.HasSuffix(path, "kept/new.txt") }) {
							t.Fatalf("changes = %v, %v, want the worker's new file", changed, err)
						}
						return
					}
					if err == nil {
						t.Fatalf("the comparison gave %v without an error", changed)
					}
				})
			}
		}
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
		WorkspaceRoot:         overlay,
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
	exists, err := session.OverlayFolderExists(&api.WorkerTask{WorkspaceRoot: branch})
	testutil.FailErr(t, "read the root", err)
	if exists {
		t.Fatal("OverlayFolderExists accepted a symlink root")
	}
	readable, err := session.OverlayChangesReadable(&api.WorkerTask{WorkspaceRoot: branch})
	testutil.FailErr(t, "read changes availability", err)
	if readable {
		t.Fatal("OverlayChangesReadable accepted a symlink root")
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
		WorkspaceRoot:         overlay,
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
		WorkspaceRoot:         filepath.Join(primary, settingsoverlay.DirName(), "overlays", "gone"),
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
		WorkspaceRoot:         overlay,
		Scope:                 &scope,
		WorkspaceBaselinePath: baseline,
	}
	got := session.ResolveWorkerSummaryStatus(t.Context(), api.WorkerSummaryStatusComplete, task)
	if got != api.WorkerSummaryStatusOpen {
		t.Fatalf("eligible status = %q want open", got)
	}
	got = session.ResolveWorkerSummaryStatus(t.Context(), api.WorkerSummaryStatusComplete, task)
	if got != api.WorkerSummaryStatusOpen {
		t.Fatalf("unmet status = %q want partial", got)
	}
}
