package resultlanding_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/resultlanding"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBranchDeltaShowsPrimaryToBranchDiff(t *testing.T) {
	delta := resultlanding.BranchDelta("line1\nline2\n", "line1\nline2 changed\n")
	if !strings.Contains(delta, "- line2") {
		t.Fatalf("delta=%q", delta)
	}
	if !strings.Contains(delta, "+ line2 changed") {
		t.Fatalf("delta=%q", delta)
	}
}

func TestBranchDeltaEmptyWhenIdentical(t *testing.T) {
	if got := resultlanding.BranchDelta("same\n", "same\n"); got != "" {
		t.Fatalf("delta=%q want empty", got)
	}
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
				WorkspacePath: primary, WorkspaceRoot: branch, WorkspaceBaselinePath: baseline,
				MergeStatus: api.WorkerMergeStatusPending, Status: api.WorkerStatusComplete,
				Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{path}},
			}
			testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
			svc := &resultlanding.MergeService{Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task}, Store: &mergeStoreStub{}, Reject: mergeRejectFmt(t), DataDir: t.TempDir()}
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
		WorkspaceRoot:         branchRoot,
		WorkspaceBaselinePath: raw,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	assessment, err := (*resultlanding.MergeService)(nil).AssessWorkspaceFiles(context.Background(), resultlanding.ChatResults{SessionID: "sess"}, task, []string{"f.go"})
	testutil.FailErr(t, "AssessWorkspaceFiles", err)
	if len(assessment.CleanPaths) != 1 || assessment.CleanPaths[0] != "f.go" {
		t.Fatalf("expected safe merge with content baseline: %+v", assessment)
	}
}

func TestAssessWorkspaceFilesDetectsDeletedBranchFile(t *testing.T) {
	primary := t.TempDir()
	branchRoot := t.TempDir()
	baseBody := "package main\n"
	testutil.FailErr(t, "write primary", os.WriteFile(filepath.Join(primary, "main.go"), []byte(baseBody), 0o644))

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
		WorkspaceRoot:         branchRoot,
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go"}},
		WorkspaceBaselinePath: raw,
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)

	got, err := (*resultlanding.MergeService)(nil).AssessWorkspaceFiles(context.Background(), resultlanding.ChatResults{SessionID: "sess-1"}, task, []string{"main.go"})
	testutil.FailErr(t, "assess deletion", err)
	if len(got.DeletedPaths) != 1 || got.DeletedPaths[0] != "main.go" {
		t.Fatalf("DeletedPaths=%v want [main.go]", got.DeletedPaths)
	}
}
