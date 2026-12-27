package worker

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

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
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
	ready, _ := readyResolutionForConflict(artifactConflict("cache/foo.pyc"))
	if ready.Action != api.WorkerPromoteResolutionActionDrop {
		t.Fatalf("action = %q want drop", ready.Action)
	}
	if !ready.NeedsReview {
		t.Fatal("opaque worker bytes must not be discarded without a choice")
	}
	if automatic := readyResolutionsToPromote([]api.WorkerReadyResolution{ready}, true); len(automatic) != 0 {
		t.Fatalf("opaque path entered automatic promotion: %+v", automatic)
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
	task := &api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: dir, WorkerFolders: api.WorkerFolders{WorkspaceRoot: filepath.Join(dir, ".overlay")}}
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

func TestProposeReconciledContentCleanThreeWay(t *testing.T) {
	c := PromoteConflict{
		Base:    "a\nb\n",
		Primary: "a\nb\n",
		Branch:  "a\nc\n",
	}
	proposed, reconciled := ProposeReconciledContent(c)
	if !reconciled {
		t.Fatal("expected reconciled")
	}
	if proposed != "a\nc\n" {
		t.Fatalf("proposed=%q", proposed)
	}
}

func TestProposeReconciledContentCombinesNonoverlappingEdits(t *testing.T) {
	c := PromoteConflict{
		Base:    "a\nb\nc\nd\ne\n",
		Primary: "a\nx\nc\nd\ne\n",
		Branch:  "a\nb\nc\ny\ne\n",
	}
	proposed, reconciled := ProposeReconciledContent(c)
	if !reconciled {
		t.Fatal("expected reconciled")
	}
	if !strings.Contains(proposed, "x") {
		t.Fatalf("primary sibling change missing: %q", proposed)
	}
	if !strings.Contains(proposed, "y") {
		t.Fatalf("branch intent missing: %q", proposed)
	}
}

func TestProposeReconciledContentRequiresChoiceForOverlappingEdits(t *testing.T) {
	c := PromoteConflict{Base: "value=base\n", Primary: "value=primary\n", Branch: "value=worker\n"}
	proposed, reconciled := ProposeReconciledContent(c)
	if reconciled || proposed != "" {
		t.Fatalf("overlap silently reconciled: %q (%v)", proposed, reconciled)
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
		WorkerFolders:   api.WorkerFolders{WorkspaceRoot: filepath.Join(base, "branch")},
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
	plan, mutates, err := preparePromoteResolution(context.Background(), promote, task, res, nil, checkpoint.ManifestEntry{})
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

func TestDropRequiresReadableDirectorySelection(t *testing.T) {
	f := newLayeredWorkerFixture(t, nil)
	task := f.claim(t)
	dir := filepath.Join(task.WorkspaceRoot, "out")
	completed := f.completeWithChange(t, task, func() {
		testutil.FailErr(t, "create output", os.Mkdir(dir, 0o755))
		testutil.FailErr(t, "write output", os.WriteFile(filepath.Join(dir, "child"), []byte("first"), 0o644))
		testutil.FailErr(t, "write sibling", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte("package changed\n"), 0o644))
	})
	svc := newMergeServiceForFixture(t, f)
	ctx := t.Context()
	_, err := svc.PreviewForSession(ctx, "", completed.ID, "", nil)
	testutil.FailErr(t, "preview", err)
	work, err := svc.resolvePromoteWork(ctx, "", completed.ID)
	testutil.FailErr(t, "resolve published result", err)
	defer work.lease.Release()
	if work.checkpointID == "" {
		t.Fatal("missing published result")
	}
	testutil.FailErr(t, "move later output", os.Rename(dir, filepath.Join(task.WorkspaceRoot, "later")))
	in := api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{{Path: "out/child", Action: api.WorkerPromoteResolutionActionDrop}}}
	failure := errors.New("round unavailable")
	reads := 0
	session.SetRoundCheckpoints(func(_ context.Context, id string) (workerrecords.Round, bool, error) {
		reads++
		if reads == 2 {
			return workerrecords.Round{}, false, failure
		}
		return workerrecords.Round{JobID: id, CheckpointID: work.checkpointID, SettledAt: "2026-01-01T00:00:00Z"}, true, nil
	})
	t.Cleanup(func() { session.SetRoundCheckpoints(nil) })
	_, paths, _, err := svc.preparePromoteOverlayPlans(ctx, work, in)
	if !errors.Is(err, failure) || len(paths) != 0 {
		t.Fatalf("failed directory read after preview: reads=%d paths=%v err=%v", reads, paths, err)
	}
	assertFileHolds(t, filepath.Join(f.source, "main.go"), "package main\n")
	assertFileHolds(t, filepath.Join(task.WorkspaceRoot, "later", "child"), "first")
}

func TestDropRefusesUnreadableLiveParent(t *testing.T) {
	for _, side := range []string{"branch", "project"} {
		t.Run(side, func(t *testing.T) {
			branch, project := t.TempDir(), t.TempDir()
			root := branch
			if side == "project" {
				root = project
			}
			testutil.FailErr(t, "make parent unreadable", os.Symlink("loop", filepath.Join(root, "loop")))
			testbaseline.RecordBranch(t, "root", project, branch)
			task := &api.WorkerTask{WorkerFolders: testbaseline.Folders(t, branch), WorkspacePath: project}
			const child = "loop/child"
			work := promoteWork{task: task, paths: []string{child}}
			in := api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{{Path: child, Action: api.WorkerPromoteResolutionActionDrop}}}
			_, paths, _, err := new(MergeService).preparePromoteOverlayPlans(t.Context(), work, in)
			var pathErr *os.PathError
			if !errors.As(err, &pathErr) || pathErr.Path != filepath.Join(root, child) || len(paths) != 0 {
				t.Fatalf("unreadable %s parent: paths=%v err=%v", side, paths, err)
			}
		})
	}
}
