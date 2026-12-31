package promotion

import (
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBranchDeltaShowsPrimaryToBranchDiff(t *testing.T) {
	delta := worker.BranchDelta("line1\nline2\n", "line1\nline2 changed\n")
	if !strings.Contains(delta, "- line2") {
		t.Fatalf("delta=%q", delta)
	}
	if !strings.Contains(delta, "+ line2 changed") {
		t.Fatalf("delta=%q", delta)
	}
}

func TestBranchDeltaEmptyWhenIdentical(t *testing.T) {
	if got := worker.BranchDelta("same\n", "same\n"); got != "" {
		t.Fatalf("delta=%q want empty", got)
	}
}

func TestBranchDeltaLineOperationsAndSizeBounds(t *testing.T) {
	t.Run("line removed with surrounding context", func(t *testing.T) {
		got := worker.BranchDelta("keep1\nremoved\nkeep2\nkeep3\n", "keep1\nkeep2\nkeep3\n")
		if got != "- removed" {
			t.Fatalf("removed line delta = %q, want %q", got, "- removed")
		}
	})

	t.Run("line added with surrounding context", func(t *testing.T) {
		got := worker.BranchDelta("keep1\nkeep2\nkeep3\n", "keep1\nadded\nkeep2\nkeep3\n")
		if got != "+ added" {
			t.Fatalf("added line delta = %q, want %q", got, "+ added")
		}
	})

	t.Run("line replaced with surrounding context", func(t *testing.T) {
		got := worker.BranchDelta("keep1\nold\nkeep2\n", "keep1\nnew\nkeep2\n")
		if got != "- old\n+ new" {
			t.Fatalf("replaced line delta = %q, want %q", got, "- old\n+ new")
		}
	})

	t.Run("single long utf8 line clamped on whole character boundary", func(t *testing.T) {
		longLine := "x" + strings.Repeat("é", 3000) + "\n"
		got := worker.BranchDelta("", longLine)
		if !utf8.ValidString(got) {
			t.Fatalf("clamped delta is not valid UTF-8")
		}
		if !strings.HasPrefix(got, "+ xé") || !strings.HasSuffix(got, "\n…") {
			t.Fatalf("long line delta missing prefix/ellipsis: len=%d suffix=%q", len(got), got[max(0, len(got)-16):])
		}
		if len(got) > 4096+len("\n…") {
			t.Fatalf("long line delta len = %d, want <= %d", len(got), 4096+len("\n…"))
		}
	})

	t.Run("long appended tail bounded by max size", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("keep\n")
		for i := range 400 {
			fmt.Fprintf(&sb, "appended-line-%04d-with-extra-text\n", i)
		}
		got := worker.BranchDelta("keep\n", sb.String())
		if !strings.HasPrefix(got, "+ appended-line-0000") || !strings.HasSuffix(got, "\n…") {
			t.Fatalf("long tail delta missing prefix/ellipsis: len=%d", len(got))
		}
		if len(got) > 4096+len("\n…") {
			t.Fatalf("long tail delta len = %d, want <= %d", len(got), 4096+len("\n…"))
		}
	})

	t.Run("diff exceeding max cells reports single summary line without unchanged lines", func(t *testing.T) {
		sharedHeader := "unchanged-top-1\nunchanged-top-2\n"
		primary := sharedHeader + strings.Repeat("old-only\n", 6000)
		branch := sharedHeader + strings.Repeat("new-only\n", 6000)
		got := worker.BranchDelta(primary, branch)
		if got == "" {
			t.Fatal("oversized delta returned empty string")
		}
		if strings.Contains(got, "\n") {
			t.Fatalf("oversized delta should be one line, got %q", got)
		}
		if strings.HasPrefix(got, "+") || strings.HasPrefix(got, "-") {
			t.Fatalf("oversized delta must not have +/- prefix, got %q", got)
		}
		if strings.Contains(got, "unchanged-top-1") || strings.Contains(got, "unchanged-top-2") {
			t.Fatalf("oversized delta must not list unchanged top lines, got %q", got)
		}
	})
}

func TestExecuteFailureCodeLLMTimeout(t *testing.T) {
	err := errors.Join(promptloop.ErrLLMTurnTimeout, context.DeadlineExceeded)
	if got := worker.ExecuteFailureCode(err); got != "worker_model_timeout" {
		t.Fatalf("ExecuteFailureCode = %q want worker_model_timeout", got)
	}
}

func TestExecuteFailureCodeWorkspaceSetup(t *testing.T) {
	if got := worker.ExecuteFailureCode(errors.Join(worker.ErrWorkerBranchClaimFailed, workspace.ErrWorkspaceStorageExhausted)); got != "worker_workspace_disk_full" {
		t.Fatalf("storage failure code = %q want worker_workspace_disk_full", got)
	}
	if got := worker.ExecuteFailureCode(errors.Join(worker.ErrWorkerBranchClaimFailed, errors.New("permission denied"))); got != "worker_workspace_unavailable" {
		t.Fatalf("workspace failure code = %q want worker_workspace_unavailable", got)
	}
	if got := worker.ExecuteFailureCode(promptloop.ErrOwnerUnsettled); got != "worker_owner_unsettled" {
		t.Fatalf("owner unsettled code = %q want worker_owner_unsettled", got)
	}
}

func TestTaskRootRefsUsesBranchSnapshotAfterProjectRename(t *testing.T) {
	ctx := t.Context()
	reg := projecttest.NewRegistry(t)
	p, err := reg.Create(ctx, project.CreateParams{Roots: []project.AttachRootParams{
		{Path: t.TempDir(), Label: "app"}, {Path: t.TempDir(), Label: "docs"},
	}})
	testutil.FailErr(t, "create project", err)
	roots := project.RootRefsFrom(p)
	mgr := workspace.NewManager(filepath.Join(t.TempDir(), "branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	binding, _, err := mgr.CreateWorkerBranch(ctx, roots, roots[0].ID, "job-1")
	testutil.FailErr(t, "create workspace", err)
	renamed := "manuals"
	_, err = reg.PatchRoot(ctx, p.ID, roots[1].ID, project.PatchRootParams{Label: &renamed})
	testutil.FailErr(t, "rename root", err)

	refs := worker.TaskRootRefs(ctx, &api.WorkerTask{ProjectID: p.ID, WorkerFolders: api.WorkerFolders{WorkspaceStateRoot: binding.StateRoot, WorkspaceRoot: binding.Root}}, reg)
	if len(refs) != 2 || refs[1].Label != "docs" || refs[1].ID != roots[1].ID {
		t.Fatalf("refs = %+v", refs)
	}
}

type failProjectStore struct{ t *testing.T }

func (p failProjectStore) Get(context.Context, string) (*project.Project, error) {
	p.t.Fatalf("TaskRootRefs must not read registered project folders for a chat job")
	return nil, nil
}

func TestTaskRootRefsNeverReadsProjectStoreForChatJob(t *testing.T) {
	t.Run("uses recorded workspace roots", func(t *testing.T) {
		task := &api.WorkerTask{
			ProjectID:       "proj-1",
			ParentSessionID: "chat-1",
			WorkspaceRootID: "r1",
			WorkspacePath:   "/wt/repo",
			WorkspaceRoots: []api.WorkerJobRoot{
				{ID: "r1", Label: "repo", Path: "/wt/repo", IsPrimary: true},
				{ID: "r2", Label: "extra", Path: "/other/extra"},
			},
		}
		refs := worker.TaskRootRefs(t.Context(), task, failProjectStore{t: t})
		if len(refs) != 2 || refs[0].Path != "/wt/repo" || refs[1].Path != "/other/extra" {
			t.Fatalf("TaskRootRefs = %+v, want recorded chat roots", refs)
		}
	})

	t.Run("falls back to task workspace path without reading project store", func(t *testing.T) {
		task := &api.WorkerTask{
			ProjectID:       "proj-1",
			ParentSessionID: "chat-1",
			WorkspaceRootID: "r1",
			WorkspacePath:   "/wt/repo",
		}
		refs := worker.TaskRootRefs(t.Context(), task, failProjectStore{t: t})
		if len(refs) != 1 || refs[0].Path != "/wt/repo" || refs[0].ID != "r1" {
			t.Fatalf("TaskRootRefs = %+v, want single task path", refs)
		}
	})
}

func TestPromoteOverlayDoesNotInferSatisfiedEditsFromLinePresence(t *testing.T) {
	for _, tc := range []struct {
		name, base, primary, branch string
	}{
		{"indentation", "a\nb\nc\n", "a\n b\nc\n", "a\n  b\nc\n"},
		{"multiplicity", "a\nb\nc\n", "a\nb\nb\nc\n", "a\nb\nb\nb\nc\n"},
		{"ordering", "a\nb\nc\nd\n", "a\nc\nb\nd\n", "a\nd\nb\nc\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary, branch := t.TempDir(), t.TempDir()
			path := "content.txt"
			testutil.FailErr(t, "write baseline", os.WriteFile(filepath.Join(primary, path), []byte(tc.base), 0o644))
			baseline := workspaceBaselinePath(t, primary)
			testutil.FailErr(t, "change primary", os.WriteFile(filepath.Join(primary, path), []byte(tc.primary), 0o644))
			testutil.FailErr(t, "change worker", os.WriteFile(filepath.Join(branch, path), []byte(tc.branch), 0o644))
			task := &api.WorkerTask{
				ID: "content-identity", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
				WorkspacePath: primary, WorkerFolders: testbaseline.Folders(t, branch), WorkspaceBaselinePath: baseline,
				MergeStatus: api.WorkerMergeStatusPending, Status: api.WorkerStatusComplete,
				Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{path}},
			}
			testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
			svc := &worker.MergeService{Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task}, Store: &mergeStoreStub{}, Reject: mergeRejectFmt(t), DataDir: t.TempDir()}
			out, err := svc.PromoteOverlay(t.Context(), "parent", task.ID, api.PromoteOverlayInput{})
			if err == nil || len(out.Conflicts) != 1 || out.OverlayPromotion != nil {
				t.Fatalf("overlapping structural edit accepted: result=%+v error=%v", out, err)
			}
			assertFileContent(t, filepath.Join(primary, path), tc.primary)
		})
	}
}

func TestAssessPromoteSafeWithPrimaryContentBaselineDespiteOverlayMtime(t *testing.T) {
	dir := t.TempDir()
	primaryPath := filepath.Join(dir, "f.go")
	branchRoot := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-overlay")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branchRoot, 0o755))
	content := []byte("package f\n")
	testutil.FailErr(t, "WriteFile primary", os.WriteFile(primaryPath, content, 0o644))
	past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	testutil.FailErr(t, "Chtimes primary", os.Chtimes(primaryPath, past, past))

	branchPath := filepath.Join(branchRoot, "f.go")
	testutil.FailErr(t, "WriteFile branch", os.WriteFile(branchPath, append(content, '\n', '/'), 0o644))

	primaryBaseline := testbaseline.Capture(t, "root", dir)

	raw := primaryBaseline
	task := &api.WorkerTask{
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         dir,
		WorkerFolders:         testbaseline.Folders(t, branchRoot),
		WorkspaceBaselinePath: raw,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	assessment, err := worker.AssessPromotePaths3Way(context.Background(), nil, worker.ChatResults{SessionID: "sess"}, task, []string{"f.go"})
	testutil.FailErr(t, "AssessPromotePaths3Way", err)
	if len(assessment.CleanPaths) != 1 || assessment.CleanPaths[0] != "f.go" {
		t.Fatalf("expected safe merge with content baseline: %+v", assessment)
	}
}

func TestAssessPromotePaths3WayDetectsDeletedBranchFile(t *testing.T) {
	primary := t.TempDir()
	branchRoot := t.TempDir()
	baseBody := "package main\n"
	testutil.FailErr(t, "write primary", os.WriteFile(filepath.Join(primary, "main.go"), []byte(baseBody), 0o600))

	baseline := map[string]testbaseline.File{
		"main.go": {MtimeNano: 1, Content: baseBody},
	}
	raw := testbaseline.FromFiles(t, "root", baseline)
	testutil.FailErr(t, "write metadata", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branchRoot), workspace.JobMeta{
		Roots:            []workspace.JobMetaRoot{{ID: "root", Label: "root", Path: primary, IsPrimary: true}},
		SnapshotComplete: true,
	}))

	task := &api.WorkerTask{
		ID:                    "job-delete",
		ParentSessionID:       "sess-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         primary,
		WorkerFolders:         testbaseline.Folders(t, branchRoot),
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go"}},
		WorkspaceBaselinePath: raw,
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)

	got, err := worker.AssessPromotePaths3Way(context.Background(), nil, worker.ChatResults{SessionID: "sess-1"}, task, []string{"main.go"})
	testutil.FailErr(t, "assess deletion", err)
	if len(got.DeletedPaths) != 1 || got.DeletedPaths[0] != "main.go" {
		t.Fatalf("DeletedPaths=%v want [main.go]", got.DeletedPaths)
	}
}

func TestBranchDeltaBoundsSingleLongAddedLine(t *testing.T) {
	t.Parallel()
	delta := worker.BranchDelta("base\n", "base\n"+strings.Repeat("x", 6000)+"\n")
	if len(delta) > 4096 {
		t.Fatalf("BranchDelta len=%d exceeds 4096 byte limit", len(delta))
	}
}
