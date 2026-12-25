package resultlanding

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFormatHunkSummaryLineIncludesLineRange(t *testing.T) {
	line := formatHunkSummaryLine(api.WorkerMergeHunk{
		StartLine: 12,
		EndLine:   18,
		Primary:   "primary text",
		Branch:    "branch text",
	})
	if !strings.HasPrefix(line, "L12-18:") {
		t.Fatalf("line = %q want L12-18 prefix", line)
	}
	if !strings.Contains(line, "primary:") || !strings.Contains(line, "branch:") {
		t.Fatalf("line = %q want both sides", line)
	}
}

func TestPromoteFileLockSerializesWritersAcrossServiceInstances(t *testing.T) {
	hostData := t.TempDir()
	first, err := acquirePromoteFileLock(t.Context(), hostData)
	testutil.FailErr(t, "acquire first promote lock", err)

	blockedCtx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	if _, err := acquirePromoteFileLock(blockedCtx, hostData); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("competing promote lock = %v", err)
	}
	first.release()
	second, err := acquirePromoteFileLock(t.Context(), hostData)
	testutil.FailErr(t, "acquire promote lock after release", err)
	second.release()
}

func TestNotifyMergeWorktreeChanged(t *testing.T) {
	dir := t.TempDir()
	abs, err := filepath.Abs(dir)
	testutil.FailErr(t, "abs", err)

	var mu sync.Mutex
	var kinds []repochange.Kind
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir != abs {
			return
		}
		mu.Lock()
		kinds = append(kinds, ev.Kind)
		mu.Unlock()
	}))

	notifyMergeWorktreeChanged(t.Context(), &api.WorkerTask{WorkspacePath: dir}, []projectroot.RootRef{{Path: dir}})
	mu.Lock()
	defer mu.Unlock()
	if len(kinds) != 1 || kinds[0] != repochange.WorktreeChanged {
		t.Fatalf("kinds = %v want [WorktreeChanged]", kinds)
	}
}

func TestReadyResolutionArtifactDrop(t *testing.T) {
	ready := readyResolutionForConflict(artifactConflict("cache/foo.pyc"))
	if ready.Action != api.WorkerPromoteResolutionActionDrop {
		t.Fatalf("action = %q want drop", ready.Action)
	}
	if !ready.NeedsReview {
		t.Fatal("opaque worker bytes must not be discarded without a choice")
	}
	if ready.PathClass != "artifact" {
		t.Fatalf("path_class = %q want artifact", ready.PathClass)
	}
}

func TestApplyPromoteResolutionDropKeepsPrimary(t *testing.T) {
	dir := t.TempDir()
	rel := "cache/foo.pyc"
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	testutil.FailErr(t, "mkdir cache", os.MkdirAll(filepath.Dir(abs), 0o755))
	testutil.FailErr(t, "write pyc", os.WriteFile(abs, []byte{0, 1}, 0o600))
	task := &api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: dir, WorkspaceRoot: filepath.Join(dir, ".overlay")}
	err := applyTestPromoteResolution(task, nil, api.WorkerPromoteResolution{
		Path:   rel,
		Action: api.WorkerPromoteResolutionActionDrop,
	})
	testutil.FailErr(t, "drop", err)
	got, err := os.ReadFile(abs)
	testutil.FailErr(t, "read after drop", err)
	if !bytes.Equal(got, []byte{0, 1}) {
		t.Fatalf("primary after drop = %v", got)
	}
}

func TestKeepBothEmptyContentDoesNotEmptyFile(t *testing.T) {
	base := t.TempDir()
	primary := filepath.Join(base, "proj")
	if err := os.MkdirAll(primary, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	const rel = "shared.go"
	original := []byte("package main\nfunc funcA(){}\n")
	if err := os.WriteFile(filepath.Join(primary, rel), original, 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	roots := []projectroot.RootRef{{ID: "p", Label: "a", Path: primary, IsPrimary: true}}
	task := &api.WorkerTask{
		ProjectID:       testdbseed.DefaultProjectID,
		WorkspacePath:   primary,
		WorkspaceRoot:   filepath.Join(base, "branch"),
		WorkspaceRootID: "p",
	}

	err := applyTestPromoteResolution(task, roots, api.WorkerPromoteResolution{
		Path:   rel,
		Action: api.WorkerPromoteResolutionActionKeepBoth,
	})
	if err == nil {
		t.Fatal("keep_both with empty content must return an error, not silently apply")
	}
	data, readErr := os.ReadFile(filepath.Join(primary, rel))
	testutil.FailErr(t, "read primary file", readErr)
	if string(data) != string(original) {
		t.Fatalf("primary file must be unchanged, got %q", data)
	}
}

func applyTestPromoteResolution(task *api.WorkerTask, roots []projectroot.RootRef, res api.WorkerPromoteResolution) error {
	if task == nil {
		return nil
	}
	promote := PromoteRootsForTask(task, roots)
	plan, mutates, err := preparePromoteResolution(promote, task, promote.Roots, "", res, nil)
	if err != nil || !mutates {
		return err
	}
	dataDir, err := os.MkdirTemp("", "promote-resolution-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dataDir) }()
	tx, err := beginPromoteTransaction(dataDir, task.ID, []promoteMutation{plan})
	if err != nil {
		return err
	}
	if err := tx.apply(context.Background(), promote, task); err != nil {
		return err
	}
	return tx.close()
}

func TestExpandOverlayPromoteFilesMultiRootUsesStructuredMappingOnCollision(t *testing.T) {
	branchRoot := t.TempDir()
	primaryRoot := t.TempDir()
	secondaryRoot := t.TempDir()
	roots := []projectroot.RootRef{
		{ID: "primary-id", Label: "app", Path: primaryRoot, IsPrimary: true},
		{ID: "secondary-id", Label: "docs", Path: secondaryRoot},
	}
	primaryDir, err := projectroot.BranchDirForID(roots[0].ID)
	testutil.FailErr(t, "primary branch dir", err)
	secondaryDir, err := projectroot.BranchDirForID(roots[1].ID)
	testutil.FailErr(t, "secondary branch dir", err)

	// Entries directly under the branch root that share spellings with model paths.
	testutil.FailErr(t, "mkdir decoy dir at branch root", os.MkdirAll(filepath.Join(branchRoot, "conflict.txt"), 0o700))
	testutil.FailErr(t, "write decoy child under branch root conflict.txt", os.WriteFile(filepath.Join(branchRoot, "conflict.txt", "decoy.txt"), []byte("decoy"), 0o600))
	testutil.FailErr(t, "mkdir decoy @docs at branch root", os.MkdirAll(filepath.Join(branchRoot, "@docs"), 0o700))
	testutil.FailErr(t, "write decoy @docs/guide.md at branch root", os.WriteFile(filepath.Join(branchRoot, "@docs", "guide.md"), []byte("decoy"), 0o600))

	realPrimaryFile := filepath.Join(branchRoot, primaryDir, "conflict.txt")
	testutil.FailErr(t, "mkdir primary branch dir", os.MkdirAll(filepath.Dir(realPrimaryFile), 0o700))
	testutil.FailErr(t, "write primary conflict.txt", os.WriteFile(realPrimaryFile, []byte("real-primary"), 0o600))

	realSecondaryFile := filepath.Join(branchRoot, secondaryDir, "sub", "guide.md")
	testutil.FailErr(t, "mkdir secondary branch dir", os.MkdirAll(filepath.Dir(realSecondaryFile), 0o700))
	testutil.FailErr(t, "write secondary guide.md", os.WriteFile(realSecondaryFile, []byte("real-secondary"), 0o600))

	promote := PromoteRoots{BranchRoot: branchRoot, Roots: roots}
	got, err := expandOverlayPromoteFiles(promote, []string{"conflict.txt", "@docs/sub", secondaryDir + "/sub/guide.md"})
	testutil.FailErr(t, "expandOverlayPromoteFiles", err)
	want := []string{"@docs/sub/guide.md", "conflict.txt"}
	if !slices.Equal(got, want) {
		t.Fatalf("expandOverlayPromoteFiles = %v, want %v", got, want)
	}
}
