package worker_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromoteOverlayLandsChangesOutsideSuggestedPaths(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	testutil.FailErr(t, "primary in.go", os.WriteFile(filepath.Join(dir, "in.go"), []byte("package main\n"), 0o644))

	branch := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-scope")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branch, 0o755))
	testutil.FailErr(t, "branch in.go", os.WriteFile(filepath.Join(branch, "in.go"), []byte("package main\n// edit\n"), 0o644))
	testutil.FailErr(t, "branch artifact", os.WriteFile(filepath.Join(branch, ".DS_Store"), []byte("junk"), 0o644))

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"in.go"}}
	task := &api.WorkerTask{
		ID:                    "job-scope",
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         dir,
		WorkerFolders:         testbaseline.Folders(t, branch),
		MergeStatus:           api.WorkerMergeStatusPending,
		AgentType:             "implementer",
		Scope:                 &scope,
		WorkspaceBaselinePath: workspaceBaselinePath(t, dir),
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	svc := &worker.MergeService{
		Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task},

		Store:  &mergeStoreStub{},
		Reject: mergeRejectFmt(t),
	}

	out, err := svc.PromoteOverlay(ctx, "parent-1", "job-scope", api.PromoteOverlayInput{})
	testutil.FailErr(t, "PromoteOverlay", err)
	if out.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status=%q want merged", out.Status)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "in.go")); err != nil || string(got) != "package main\n// edit\n" {
		t.Fatalf("suggested-path work not landed: %q err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, ".DS_Store")); err != nil || string(got) != "junk" {
		t.Fatalf("change outside suggestion not landed: %q err=%v", got, err)
	}
}

func TestPromoteOverlayFolderDrop(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(dir, "pkg"), 0o755))
	testutil.FailErr(t, "primary a.go", os.WriteFile(filepath.Join(dir, "pkg", "a.go"), []byte("package pkg\n"), 0o644))

	branch := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-drop")
	testutil.FailErr(t, "mkdir branch dep", os.MkdirAll(filepath.Join(branch, "pkg", "dep"), 0o755))
	testutil.FailErr(t, "branch a.go", os.WriteFile(filepath.Join(branch, "pkg", "a.go"), []byte("package pkg\n// edit\n"), 0o644))
	testutil.FailErr(t, "branch deped", os.WriteFile(filepath.Join(branch, "pkg", "dep", "x.go"), []byte("package dep\n"), 0o644))

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"pkg"}}
	task := &api.WorkerTask{
		ID:                    "job-drop",
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         dir,
		WorkerFolders:         testbaseline.Folders(t, branch),
		MergeStatus:           api.WorkerMergeStatusPending,
		AgentType:             "implementer",
		Scope:                 &scope,
		WorkspaceBaselinePath: workspaceBaselinePath(t, dir),
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	svc := &worker.MergeService{
		Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task},

		Store:  &mergeStoreStub{},
		Reject: mergeRejectFmt(t),
	}

	out, err := svc.PromoteOverlay(ctx, "parent-1", "job-drop", api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{
			{Path: "pkg/dep/", Action: api.WorkerPromoteResolutionActionDrop},
		},
	})
	testutil.FailErr(t, "PromoteOverlay folder drop", err)
	if out.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status=%q want merged", out.Status)
	}
	if _, err := os.Stat(filepath.Join(dir, "pkg", "a.go")); err != nil {
		t.Fatalf("changed file should land: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pkg", "dep", "x.go")); !os.IsNotExist(err) {
		t.Fatalf("dropped subtree must not land: err=%v", err)
	}
}

func TestPromoteOverlaySyntaxRefusalCountsAndDropClearsRefusal(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(dir, "src"), 0o755))
	testutil.FailErr(t, "primary ok.go", os.WriteFile(filepath.Join(dir, "src", "ok.go"), []byte("package src\n"), 0o644))

	branch := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-syntax-drop")
	testutil.FailErr(t, "mkdir branch src", os.MkdirAll(filepath.Join(branch, "src"), 0o755))
	testutil.FailErr(t, "mkdir branch gen", os.MkdirAll(filepath.Join(branch, "gen"), 0o755))
	testutil.FailErr(t, "branch ok.go", os.WriteFile(filepath.Join(branch, "src", "ok.go"), []byte("package src\n\nfunc Ok() {}\n"), 0o644))
	testutil.FailErr(t, "branch broken in scope", os.WriteFile(filepath.Join(branch, "src", "broken.go"), []byte("package src\nfunc (\n"), 0o644))
	testutil.FailErr(t, "branch broken gen a", os.WriteFile(filepath.Join(branch, "gen", "a.go"), []byte("package gen\nfunc (\n"), 0o644))
	testutil.FailErr(t, "branch broken gen b", os.WriteFile(filepath.Join(branch, "gen", "b.py"), []byte("def broken(:\n    pass\n"), 0o644))

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"src"}}
	task := &api.WorkerTask{
		ID:                    "job-syntax-drop",
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         dir,
		WorkerFolders:         testbaseline.Folders(t, branch),
		MergeStatus:           api.WorkerMergeStatusPending,
		AgentType:             "implementer",
		Scope:                 &scope,
		WorkspaceBaselinePath: workspaceBaselinePath(t, dir),
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)

	svc := &worker.MergeService{
		Queue:    &mergeQueueStub{task: task},
		Branches: &mergeQueueStub{task: task},
		Store:    &mergeStoreStub{},
		Reject:   mergeRejectFmt(t),
	}

	// Without dropping unhealthy paths, promotion is refused with full unhealthy and in-scope counts.
	_, err := svc.PromoteOverlay(ctx, "parent-1", "job-syntax-drop", api.PromoteOverlayInput{})
	if err == nil {
		t.Fatal("expected syntax refusal, got nil")
	}
	rej := toolrejection.AsToolReject(err)
	if rej == nil {
		t.Fatalf("expected *toolrejection.ToolReject, got %T: %v", err, err)
	}
	if rej.Code != policycode.OverlayPromoteSyntaxUnhealthy {
		t.Fatalf("reject code = %q, want %q", rej.Code, policycode.OverlayPromoteSyntaxUnhealthy)
	}
	if rej.Data["unhealthy_count"] != 3 {
		t.Fatalf("unhealthy_count = %v, want 3 (data=%+v)", rej.Data["unhealthy_count"], rej.Data)
	}
	if rej.Data["unhealthy_in_scope_count"] != 1 {
		t.Fatalf("unhealthy_in_scope_count = %v, want 1 (data=%+v)", rej.Data["unhealthy_in_scope_count"], rej.Data)
	}
	if task.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("merge status after syntax refusal = %q, want pending", task.MergeStatus)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "src", "ok.go")); err != nil || string(got) != "package src\n" {
		t.Fatalf("primary file modified on syntax refusal: %q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(branch, "src", "broken.go")); err != nil {
		t.Fatalf("overlay worktree file not preserved after refusal: %v", err)
	}

	// Partial drop (out-of-scope folder only) still refuses the remaining unhealthy in-scope file
	// and preserves primary and overlay state.
	_, err = svc.PromoteOverlay(ctx, "parent-1", "job-syntax-drop", api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{
			{Path: "gen/", Action: api.WorkerPromoteResolutionActionDrop},
		},
	})
	if err == nil {
		t.Fatal("expected syntax refusal after partial drop, got nil")
	}
	rej = toolrejection.AsToolReject(err)
	if rej == nil || rej.Code != policycode.OverlayPromoteSyntaxUnhealthy {
		t.Fatalf("expected OVERLAY_PROMOTE_SYNTAX_UNHEALTHY after partial drop, got %v", err)
	}
	if rej.Data["unhealthy_count"] != 1 || rej.Data["unhealthy_in_scope_count"] != 1 {
		t.Fatalf("counts after partial drop = (%v, %v), want (1, 1)", rej.Data["unhealthy_count"], rej.Data["unhealthy_in_scope_count"])
	}
	if task.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("merge status after partial-drop refusal = %q, want pending", task.MergeStatus)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "src", "ok.go")); err != nil || string(got) != "package src\n" {
		t.Fatalf("primary file modified on partial-drop refusal: %q err=%v", got, err)
	}

	// Dropping every unhealthy path (file drop + folder drop) is not refused for syntax.
	out, err := svc.PromoteOverlay(ctx, "parent-1", "job-syntax-drop", api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{
			{Path: "src/broken.go", Action: api.WorkerPromoteResolutionActionDrop},
			{Path: "gen/", Action: api.WorkerPromoteResolutionActionDrop},
		},
	})
	testutil.FailErr(t, "PromoteOverlay with drops", err)
	if out.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status = %q, want merged", out.Status)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "src", "ok.go")); err != nil || string(got) != "package src\n\nfunc Ok() {}\n" {
		t.Fatalf("clean file did not land: %q err=%v", got, err)
	}
	for _, dropped := range []string{
		filepath.Join(dir, "src", "broken.go"),
		filepath.Join(dir, "gen", "a.go"),
		filepath.Join(dir, "gen", "b.py"),
	} {
		if _, err := os.Stat(dropped); !os.IsNotExist(err) {
			t.Fatalf("dropped unhealthy path %s landed: err=%v", dropped, err)
		}
	}
}

func TestPromoteOverlaySyntaxCanceledContextPreservesCancellationGuidance(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(dir, "src"), 0o755))
	testutil.FailErr(t, "primary ok.go", os.WriteFile(filepath.Join(dir, "src", "ok.go"), []byte("package src\n"), 0o644))

	branch := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-syntax-cancel")
	testutil.FailErr(t, "mkdir branch src", os.MkdirAll(filepath.Join(branch, "src"), 0o755))
	testutil.FailErr(t, "branch broken.go", os.WriteFile(filepath.Join(branch, "src", "broken.go"), []byte("package src\nfunc (\n"), 0o644))
	testutil.FailErr(t, "branch second.go", os.WriteFile(filepath.Join(branch, "src", "second.go"), []byte("package src\nfunc (\n"), 0o644))

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"src/**"}}
	task := &api.WorkerTask{
		ID:                    "job-syntax-cancel",
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         dir,
		WorkerFolders:         testbaseline.Folders(t, branch),
		MergeStatus:           api.WorkerMergeStatusPending,
		AgentType:             "implementer",
		Scope:                 &scope,
		WorkspaceBaselinePath: workspaceBaselinePath(t, dir),
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)

	svc := &worker.MergeService{
		Queue:    &mergeQueueStub{task: task},
		Branches: &mergeQueueStub{task: task},
		Store:    &mergeStoreStub{},
		Reject:   mergeRejectFmt(t),
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := svc.PromoteOverlay(ctx, "parent-1", "job-syntax-cancel", api.PromoteOverlayInput{})
	if err == nil {
		t.Fatal("expected refusal for canceled context, got nil")
	}
	if rej := toolrejection.AsToolReject(err); rej != nil {
		if rej.Code != policycode.OverlayPromoteSyntaxUnhealthy {
			t.Fatalf("canceled syntax check returned unrelated reject code %s: %v", rej.Code, err)
		}
		if rej.Data["parse_syntax_error"] != false || rej.Data["parse_canceled"] != true {
			t.Fatalf("canceled syntax check misreported facts: %+v", rej.Data)
		}
		if _, ok := rej.Data["unhealthy_count"]; ok {
			t.Fatalf("canceled promotion must not emit partial unhealthy_count: %+v", rej.Data)
		}
	} else if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled promotion failed with unrelated error %v, want context.Canceled or cancellation reject", err)
	}
}
