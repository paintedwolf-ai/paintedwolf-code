package recovery_test

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestApplyCheckpointToViewRestoresPrimaryAndSecondaryRootGitRefs(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()

	trunkSecond := filepath.Join(fx.baseDir, "trunk-second")
	if err := os.MkdirAll(trunkSecond, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	gittest.Init(t, trunkSecond)
	writeFile(t, filepath.Join(trunkSecond, "sec.txt"), "sec-v0\n")
	gittest.CommitAll(t, trunkSecond, "initial second")

	multiPrepareReq := func(viewID, workerID string, git layeredfs.GitInterceptor) adapter.PrepareRequest {
		return adapter.PrepareRequest{
			ViewID:         viewID,
			WorkerID:       workerID,
			BackingDir:     filepath.Join(fx.baseDir, "backing-"+viewID),
			RuntimeDir:     filepath.Join(fx.baseDir, "runtime"),
			GitInterceptor: git,
			Grants: []adapter.RootGrant{
				{RootID: "primary", Label: "primary", SourcePath: fx.trunkDir, IsPrimary: true},
				{RootID: "second", Label: "second", SourcePath: trunkSecond, IsPrimary: false},
			},
		}
	}

	const workerID = "worker-multi-git-rec"
	viewA, err := fx.mountedAdp.Prepare(ctx, multiPrepareReq("view-multi-a", workerID, fx.gitMgr))
	testutil.FailErr(t, "fx.mountedAdp.Prepare failed", err)
	defer func() { _, _ = fx.mountedAdp.Release(context.Background(), viewA.ViewID) }()

	// Commit on primary root and secondary root, then capture and publish checkpoint.
	_, _ = viewA.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}, []byte("package main // primary-v1\n"), 0o644)
	wantPrimaryOID := commitOnBranch(t, privategit.NewGitExecutor(fx.gitMgr, viewA.ViewID), "feat-primary", "app.go")

	secViewID := privategit.SecondaryViewID(viewA.ViewID, "second")
	_, _ = viewA.Core.WriteFile(layeredfs.QualifiedPath{RootID: "second", Rel: "sec.txt"}, []byte("sec-v1\n"), 0o644)
	wantSecondOID := commitOnBranch(t, privategit.NewGitExecutor(fx.gitMgr, secViewID), "feat-second", "sec.txt")

	cpGit, err := fx.gitMgr.CaptureCheckpointGitState(ctx, viewA.ViewID, "cp-multi-git")
	if err != nil {
		t.Fatalf("CaptureCheckpointGitState primary: %v", err)
	}
	cpSecGit, err := fx.gitMgr.CaptureCheckpointGitState(ctx, secViewID, "cp-multi-git")
	if err != nil {
		t.Fatalf("CaptureCheckpointGitState second: %v", err)
	}
	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core:             viewA.Core,
		Store:            fx.cpStore,
		WorkerID:         workerID,
		TaskID:           "task-multi-git",
		ProjectID:        "proj-multi-git",
		SourceGeneration: "gen-1",
		SelectedRoots: []layeredfs.RootSpec{
			{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true},
			{ID: "second", Label: "second", TrunkPath: trunkSecond, IsPrimary: false},
		},
		Callbacks: checkpoint.BarrierCallbacks{
			CommitRetention: func(cCtx context.Context, cpID string, blobs, gitObjs []string) error {
				return fx.coord.CommitCheckpointRetention(cCtx, workerID, cpID, blobs, gitObjs, nil)
			},
		},
	})
	testutil.FailErr(t, "checkpoint.NewPublisher failed", err)
	manifest, err := pub.Publish(ctx, checkpoint.PublishRequest{
		CheckpointID: "cp-multi-git",
		PrivateGit: checkpoint.PrivateGitSnapshot{
			HeadRef:         cpGit.HeadSymbolic,
			Refs:            cpGit.Refs,
			RetainedObjects: append(append([]string(nil), cpGit.Artifact.ReachableOIDs...), cpSecGit.Artifact.ReachableOIDs...),
			Roots: map[string]checkpoint.RootGitRefs{
				"second": {
					HeadRef: cpSecGit.HeadSymbolic,
					Refs:    cpSecGit.Refs,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	testutil.FailErr(t, "save worker journal", fx.coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
		FormatVersion:             recovery.FormatVersion,
		WorkerID:                  workerID,
		ViewID:                    viewA.ViewID,
		TaskID:                    "task-multi-git",
		ProjectID:                 "proj-multi-git",
		AdapterID:                 fx.mountedAdp.ID(),
		LastPublishedCheckpointID: "cp-multi-git",
	}))
	// Release the source view and run garbage collection before restoring to prove one checkpoint
	// retains every captured repository across collection.
	_, err = fx.mountedAdp.Release(ctx, viewA.ViewID)
	testutil.FailErr(t, "release viewA", err)
	testutil.FailErr(t, "release git viewA", fx.gitMgr.ReleaseView(viewA.ViewID))
	_, err = fx.coord.CollectGarbage(ctx)
	testutil.FailErr(t, "CollectGarbage after multi-root publish", err)

	// Prepare a fresh view without any pre-initialized private git repos and restore the checkpoint into it.
	viewRec, err := fx.mountedAdp.Prepare(ctx, multiPrepareReq("view-multi-rec", workerID+"-rec", fx.gitMgr))
	testutil.FailErr(t, "fx.mountedAdp.Prepare failed", err)
	defer func() { _, _ = fx.mountedAdp.Release(context.Background(), viewRec.ViewID) }()
	if err := fx.coord.ApplyCheckpointToView(ctx, viewRec, manifest.Manifest); err != nil {
		t.Fatalf("ApplyCheckpointToView: %v", err)
	}

	recPrimaryExec := privategit.NewGitExecutor(fx.gitMgr, viewRec.ViewID)
	gotPrimaryOID, err := recPrimaryExec.Run(ctx, ".", "rev-parse", "refs/heads/feat-primary")
	if err != nil || strings.TrimSpace(gotPrimaryOID) != wantPrimaryOID {
		t.Fatalf("restored primary ref = %q (err=%v), want %s", strings.TrimSpace(gotPrimaryOID), err, wantPrimaryOID)
	}

	recSecExec := privategit.NewGitExecutor(fx.gitMgr, privategit.SecondaryViewID(viewRec.ViewID, "second"))
	gotSecondOID, err := recSecExec.Run(ctx, ".", "rev-parse", "refs/heads/feat-second")
	if err != nil || strings.TrimSpace(gotSecondOID) != wantSecondOID {
		t.Fatalf("restored secondary ref = %q (err=%v), want %s", strings.TrimSpace(gotSecondOID), err, wantSecondOID)
	}

	// Also verify materialized view reconstruction when AdoptMaterializedView registered the view
	// without pre-initialized Repos (so restoreRootGitRefs initializes via InitRepo on demand).
	eagerAdp := adapter.NewEagerCopyAdapter()
	viewMat, err := eagerAdp.Prepare(ctx, multiPrepareReq("view-multi-mat", workerID+"-mat", nil))
	if err != nil {
		t.Fatalf("eagerAdp.Prepare: %v", err)
	}
	defer func() { _, _ = eagerAdp.Release(context.Background(), viewMat.ViewID) }()
	var matPrimaryWT, matSecondWT string
	for _, r := range viewMat.Roots {
		switch r.RootID {
		case "primary":
			matPrimaryWT = r.WorkspacePath
		case "second":
			matSecondWT = r.WorkspacePath
		}
	}
	if err := fx.gitMgr.AdoptMaterializedView(ctx, privategit.MaterializedViewBinding{
		ViewID:      viewMat.ViewID,
		WorkerID:    workerID + "-mat",
		RootID:      "primary",
		TrunkDir:    fx.trunkDir,
		WorktreeDir: matPrimaryWT,
		Core:        viewMat.Core,
	}); err != nil {
		t.Fatalf("AdoptMaterializedView primary: %v", err)
	}
	if err := fx.gitMgr.AdoptMaterializedView(ctx, privategit.MaterializedViewBinding{
		ViewID:      privategit.SecondaryViewID(viewMat.ViewID, "second"),
		WorkerID:    workerID + "-mat",
		RootID:      "second",
		TrunkDir:    trunkSecond,
		WorktreeDir: matSecondWT,
		Core:        viewMat.Core,
	}); err != nil {
		t.Fatalf("AdoptMaterializedView second: %v", err)
	}
	if err := fx.coord.ApplyCheckpointToView(ctx, viewMat, manifest.Manifest); err != nil {
		t.Fatalf("ApplyCheckpointToView materialized: %v", err)
	}
	matPrimaryExec := privategit.NewGitExecutor(fx.gitMgr, viewMat.ViewID)
	gotMatPrimaryOID, err := matPrimaryExec.Run(ctx, ".", "rev-parse", "refs/heads/feat-primary")
	if err != nil || strings.TrimSpace(gotMatPrimaryOID) != wantPrimaryOID {
		t.Fatalf("materialized restored primary ref = %q (err=%v), want %s", strings.TrimSpace(gotMatPrimaryOID), err, wantPrimaryOID)
	}
	matSecExec := privategit.NewGitExecutor(fx.gitMgr, privategit.SecondaryViewID(viewMat.ViewID, "second"))
	gotMatSecondOID, err := matSecExec.Run(ctx, ".", "rev-parse", "refs/heads/feat-second")
	if err != nil || strings.TrimSpace(gotMatSecondOID) != wantSecondOID {
		t.Fatalf("materialized restored secondary ref = %q (err=%v), want %s", strings.TrimSpace(gotMatSecondOID), err, wantSecondOID)
	}
}

// commitOnBranch commits file on a new branch through a view's private Git and returns the commit.
func commitOnBranch(t *testing.T, exec *privategit.GitExecutor, branch, file string) string {
	t.Helper()
	ctx := t.Context()
	_, err := exec.Run(ctx, ".", "checkout", "-b", branch)
	testutil.FailErr(t, "checkout "+branch, err)
	_, err = exec.Run(ctx, ".", "add", file)
	testutil.FailErr(t, "add "+file, err)
	_, err = exec.Run(ctx, ".", "commit", "-m", "commit on "+branch)
	testutil.FailErr(t, "commit "+branch, err)
	oid, err := exec.Run(ctx, ".", "rev-parse", "HEAD")
	testutil.FailErr(t, "rev-parse "+branch, err)
	return strings.TrimSpace(oid)
}

func TestApplyCheckpointToViewReportsFileRestoreFailure(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()

	eagerAdp := adapter.NewEagerCopyAdapter()
	view, err := eagerAdp.Prepare(ctx, adapter.PrepareRequest{
		ViewID:     "view-rc13-file-err",
		WorkerID:   "worker-rc13-file-err",
		BackingDir: filepath.Join(fx.baseDir, "backing-rc13-file-err"),
		RuntimeDir: filepath.Join(fx.baseDir, "runtime"),
		Grants: []adapter.RootGrant{
			{RootID: "primary", Label: "primary", SourcePath: fx.trunkDir, IsPrimary: true},
		},
	})
	testutil.FailErr(t, "prepare materialized view", err)
	defer func() { _, _ = eagerAdp.Release(context.Background(), view.ViewID) }()

	// Place a non-directory blocker where ensureParentDirsInCore must create "blocked"
	// so restoring "blocked/child.txt" cannot create its parent directory.
	matDir := view.Roots[0].WorkspacePath
	testutil.FailErr(t, "write parent blocker", os.WriteFile(filepath.Join(matDir, "blocked"), []byte("not-a-dir"), 0o600))
	_, err = view.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "blocked"}, []byte("not-a-dir"), 0o600)
	testutil.FailErr(t, "seed core blocker", err)

	manifest := checkpoint.Manifest{
		WorkerID: "worker-rc13-file-err",
		Entries: []checkpoint.ManifestEntry{
			{
				Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "blocked/child.txt"},
				Kind: layeredfs.EntryDirectory,
			},
		},
	}
	err = fx.coord.ApplyCheckpointToView(ctx, view, manifest)
	if err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("ApplyCheckpointToView with blocked parent dir = %v, want error naming blocked", err)
	}
}

func TestApplyCheckpointToViewReportsGitHeadRestoreFailure(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()

	view, err := fx.mountedAdp.Prepare(ctx, adapter.PrepareRequest{
		ViewID:         "view-rc13-git-err",
		WorkerID:       "worker-rc13-git-err",
		BackingDir:     filepath.Join(fx.baseDir, "backing-rc13-git-err"),
		RuntimeDir:     filepath.Join(fx.baseDir, "runtime"),
		GitInterceptor: fx.gitMgr,
		Grants: []adapter.RootGrant{
			{RootID: "primary", Label: "primary", SourcePath: fx.trunkDir, IsPrimary: true},
		},
	})
	testutil.FailErr(t, "prepare mounted view", err)
	defer func() { _, _ = fx.mountedAdp.Release(context.Background(), view.ViewID) }()

	// An invalid symbolic HeadRef causes git symbolic-ref HEAD to fail.
	manifest := checkpoint.Manifest{
		WorkerID: "worker-rc13-git-err",
		PrivateGit: checkpoint.PrivateGitSnapshot{
			HeadRef: "refs/heads/invalid..branch",
		},
	}
	err = fx.coord.ApplyCheckpointToView(ctx, view, manifest)
	if err == nil || !strings.Contains(err.Error(), "symbolic-ref") {
		t.Fatalf("ApplyCheckpointToView with invalid HeadRef = %v, want symbolic-ref error", err)
	}
}

func snapshotDirTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." || rel == ".git" || strings.HasPrefix(rel, ".git"+string(filepath.Separator)) {
			if d.IsDir() && rel == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			out[filepath.ToSlash(rel)] = "<dir>"
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = string(raw)
		return nil
	})
	testutil.FailErr(t, "snapshot dir tree", err)
	return out
}

func TestApplyCheckpointToViewClearsDeletedAndReplacedDirsWithoutTouchingProject(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()

	// Seed trunk with nested files added after checkpoint capture, plus a file
	// replacing what used to be a parent directory of a deleted path.
	writeFile(t, filepath.Join(fx.trunkDir, "deleted_dir", "nested", "new_on_trunk.txt"), "trunk-deleted-new\n")
	writeFile(t, filepath.Join(fx.trunkDir, "replaced_dir", "deep", "new_on_trunk.txt"), "trunk-replaced-new\n")
	writeFile(t, filepath.Join(fx.trunkDir, "now_file"), "regular-file-now\n")

	beforeTrunk := snapshotDirTree(t, fx.trunkDir)

	replacedBody := []byte("fresh-replacement\n")
	replacedBlob, _, err := fx.cpStore.WriteBlobBytes(replacedBody)
	testutil.FailErr(t, "store replacement blob", err)

	view, err := fx.mountedAdp.Prepare(ctx, adapter.PrepareRequest{
		ViewID:     "view-clear-dirs",
		WorkerID:   "worker-clear-dirs",
		BackingDir: filepath.Join(fx.baseDir, "backing-clear-dirs"),
		RuntimeDir: filepath.Join(fx.baseDir, "runtime"),
		Grants: []adapter.RootGrant{
			{RootID: "primary", Label: "primary", SourcePath: fx.trunkDir, IsPrimary: true},
		},
	})
	testutil.FailErr(t, "prepare view", err)
	defer func() { _, _ = fx.mountedAdp.Release(context.Background(), view.ViewID) }()

	manifest := checkpoint.Manifest{
		WorkerID: "worker-clear-dirs",
		Entries: []checkpoint.ManifestEntry{
			{
				Path:    layeredfs.QualifiedPath{RootID: "primary", Rel: "deleted_dir"},
				Kind:    layeredfs.EntryAbsent,
				Deleted: true,
			},
			{
				Path:    layeredfs.QualifiedPath{RootID: "primary", Rel: "now_file/child.txt"},
				Kind:    layeredfs.EntryAbsent,
				Deleted: true,
			},
			{
				Path:              layeredfs.QualifiedPath{RootID: "primary", Rel: "replaced_dir"},
				Kind:              layeredfs.EntryDirectory,
				DirectoryReplaced: true,
				Final:             layeredfs.ChangeFinalAttr{Mode: 0o755},
			},
			{
				Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "replaced_dir/replacement.txt"},
				Kind: layeredfs.EntryRegular,
				Final: layeredfs.ChangeFinalAttr{
					Mode:   0o644,
					SHA256: replacedBlob,
					Size:   int64(len(replacedBody)),
				},
			},
		},
	}

	testutil.FailErr(t, "ApplyCheckpointToView", fx.coord.ApplyCheckpointToView(ctx, view, manifest))

	if _, err := view.Core.Lstat(layeredfs.QualifiedPath{RootID: "primary", Rel: "deleted_dir"}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("deleted_dir Lstat = %v, want fs.ErrNotExist", err)
	}
	if _, err := view.Core.Lstat(layeredfs.QualifiedPath{RootID: "primary", Rel: "replaced_dir/deep/new_on_trunk.txt"}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("replaced_dir/deep/new_on_trunk.txt Lstat = %v, want fs.ErrNotExist", err)
	}
	gotBody, err := view.Core.ReadFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "replaced_dir/replacement.txt"})
	testutil.FailErr(t, "read replacement file", err)
	if string(gotBody) != string(replacedBody) {
		t.Fatalf("replacement body = %q, want %q", string(gotBody), string(replacedBody))
	}

	afterTrunk := snapshotDirTree(t, fx.trunkDir)
	if !maps.Equal(beforeTrunk, afterTrunk) {
		t.Fatalf("project folder changed during rebuild:\nbefore: %v\nafter:  %v", beforeTrunk, afterTrunk)
	}
}

func TestApplyCheckpointToViewRestoresDanglingSymlinkWithXattrs(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()

	view, err := fx.mountedAdp.Prepare(ctx, adapter.PrepareRequest{
		ViewID:     "view-dangling-xattr",
		WorkerID:   "worker-dangling-xattr",
		BackingDir: filepath.Join(fx.baseDir, "backing-dangling-xattr"),
		RuntimeDir: filepath.Join(fx.baseDir, "runtime"),
		Grants: []adapter.RootGrant{
			{RootID: "primary", Label: "primary", SourcePath: fx.trunkDir, IsPrimary: true},
		},
	})
	testutil.FailErr(t, "prepare view", err)
	defer func() { _, _ = fx.mountedAdp.Release(context.Background(), view.ViewID) }()

	linkQP := layeredfs.QualifiedPath{RootID: "primary", Rel: "dangling-link"}
	manifest := checkpoint.Manifest{
		WorkerID: "worker-dangling-xattr",
		Entries: []checkpoint.ManifestEntry{
			{
				Path: linkQP,
				Kind: layeredfs.EntrySymlink,
				Final: layeredfs.ChangeFinalAttr{
					LinkTarget: "missing/target/path",
					Xattrs: map[string][]byte{
						"user.note": []byte("kept-on-link"),
					},
				},
			},
		},
	}

	testutil.FailErr(t, "ApplyCheckpointToView dangling symlink with xattr", fx.coord.ApplyCheckpointToView(ctx, view, manifest))

	target, err := view.Core.Readlink(linkQP)
	testutil.FailErr(t, "Readlink dangling-link", err)
	if target != "missing/target/path" {
		t.Fatalf("Readlink = %q, want %q", target, "missing/target/path")
	}
	val, err := view.Core.GetXattr(linkQP, "user.note", true)
	testutil.FailErr(t, "GetXattr dangling-link", err)
	if string(val) != "kept-on-link" {
		t.Fatalf("GetXattr(user.note) = %q, want %q", string(val), "kept-on-link")
	}
}

func TestApplyCheckpointToViewFailsThenSucceedsAfterClearingBlocker(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()

	body := []byte("restored-after-retry\n")
	blobSHA, _, err := fx.cpStore.WriteBlobBytes(body)
	testutil.FailErr(t, "store retry blob", err)

	eagerAdp := adapter.NewEagerCopyAdapter()
	view, err := eagerAdp.Prepare(ctx, adapter.PrepareRequest{
		ViewID:     "view-retry-rebuild",
		WorkerID:   "worker-retry-rebuild",
		BackingDir: filepath.Join(fx.baseDir, "backing-retry-rebuild"),
		RuntimeDir: filepath.Join(fx.baseDir, "runtime"),
		Grants: []adapter.RootGrant{
			{RootID: "primary", Label: "primary", SourcePath: fx.trunkDir, IsPrimary: true},
		},
	})
	testutil.FailErr(t, "prepare materialized view", err)
	defer func() { _, _ = eagerAdp.Release(context.Background(), view.ViewID) }()

	// Block the target file path with a non-empty directory so WriteFile fails
	// and reports the step and path.
	matDir := view.Roots[0].WorkspacePath
	targetQP := layeredfs.QualifiedPath{RootID: "primary", Rel: "retry/out.txt"}
	_, err = view.Core.Mkdir(layeredfs.QualifiedPath{RootID: "primary", Rel: "retry"}, 0o755)
	testutil.FailErr(t, "mkdir retry", err)
	_, err = view.Core.Mkdir(targetQP, 0o755)
	testutil.FailErr(t, "mkdir blocker at target file path", err)
	testutil.FailErr(t, "mkdir materialized blocker", os.MkdirAll(filepath.Join(matDir, "retry", "out.txt"), 0o755))

	manifest := checkpoint.Manifest{
		WorkerID: "worker-retry-rebuild",
		Entries: []checkpoint.ManifestEntry{
			{
				Path: targetQP,
				Kind: layeredfs.EntryRegular,
				Final: layeredfs.ChangeFinalAttr{
					Mode:   0o644,
					SHA256: blobSHA,
					Size:   int64(len(body)),
				},
			},
		},
	}

	err = fx.coord.ApplyCheckpointToView(ctx, view, manifest)
	if err == nil || !strings.Contains(err.Error(), "write") || !strings.Contains(err.Error(), "retry/out.txt") {
		t.Fatalf("first ApplyCheckpointToView = %v, want write error naming retry/out.txt", err)
	}

	// Remove the blocker and retry the rebuild; it must now succeed.
	testutil.FailErr(t, "unlink core blocker", view.Core.Unlink(targetQP, true))
	testutil.FailErr(t, "remove materialized blocker", os.RemoveAll(filepath.Join(matDir, "retry", "out.txt")))
	testutil.FailErr(t, "second ApplyCheckpointToView", fx.coord.ApplyCheckpointToView(ctx, view, manifest))

	gotCore, err := view.Core.ReadFile(targetQP)
	testutil.FailErr(t, "read restored core file", err)
	if string(gotCore) != string(body) {
		t.Fatalf("core body = %q, want %q", string(gotCore), string(body))
	}
	gotMat, err := os.ReadFile(filepath.Join(matDir, "retry", "out.txt"))
	testutil.FailErr(t, "read restored materialized file", err)
	if string(gotMat) != string(body) {
		t.Fatalf("materialized body = %q, want %q", string(gotMat), string(body))
	}
}

func TestApplyCheckpointToViewCopiedViewReplacesSymlinkWithoutTouchingOutsideFile(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()

	outsidePath := filepath.Join(t.TempDir(), "outside.txt")
	const outsideInitial = "outside-original-content\n"
	writeFile(t, outsidePath, outsideInitial)

	restoredBody := []byte("restored-regular-file\n")
	blobSHA, _, err := fx.cpStore.WriteBlobBytes(restoredBody)
	testutil.FailErr(t, "store restored blob", err)

	eagerAdp := adapter.NewEagerCopyAdapter()
	view, err := eagerAdp.Prepare(ctx, adapter.PrepareRequest{
		ViewID:     "view-copied-symlink-replace",
		WorkerID:   "worker-copied-symlink-replace",
		BackingDir: filepath.Join(fx.baseDir, "backing-copied-symlink-replace"),
		RuntimeDir: filepath.Join(fx.baseDir, "runtime"),
		Grants: []adapter.RootGrant{
			{RootID: "primary", Label: "primary", SourcePath: fx.trunkDir, IsPrimary: true},
		},
	})
	testutil.FailErr(t, "prepare copied view", err)
	defer func() { _, _ = eagerAdp.Release(context.Background(), view.ViewID) }()

	matFile := filepath.Join(view.Roots[0].WorkspacePath, "target.txt")
	testutil.FailErr(t, "create symlink in copied view", os.Symlink(outsidePath, matFile))

	manifest := checkpoint.Manifest{
		WorkerID: "worker-copied-symlink-replace",
		Entries: []checkpoint.ManifestEntry{
			{
				Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "target.txt"},
				Kind: layeredfs.EntryRegular,
				Final: layeredfs.ChangeFinalAttr{
					Mode:   0o644,
					SHA256: blobSHA,
					Size:   int64(len(restoredBody)),
				},
			},
		},
	}

	testutil.FailErr(t, "ApplyCheckpointToView over symlink in copied view", fx.coord.ApplyCheckpointToView(ctx, view, manifest))

	gotOutside, err := os.ReadFile(outsidePath)
	testutil.FailErr(t, "read outside file", err)
	if string(gotOutside) != outsideInitial {
		t.Fatalf("outside file mutated through symlink: got %q, want %q", string(gotOutside), outsideInitial)
	}
	info, err := os.Lstat(matFile)
	testutil.FailErr(t, "lstat restored copied file", err)
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("copied view entry %s is still a symlink after regular-file restore", matFile)
	}
	gotMat, err := os.ReadFile(matFile)
	testutil.FailErr(t, "read restored copied file", err)
	if string(gotMat) != string(restoredBody) {
		t.Fatalf("copied view file = %q, want %q", string(gotMat), string(restoredBody))
	}
}

func TestApplyCheckpointToViewCopiedViewIgnoresENOTDIROnDeletedChildAndChecksMkdirKind(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()

	writeFile(t, filepath.Join(fx.trunkDir, "now_file"), "regular-file-now\n")
	writeFile(t, filepath.Join(fx.trunkDir, "was_file"), "becomes-dir\n")

	eagerAdp := adapter.NewEagerCopyAdapter()
	copiedView, err := eagerAdp.Prepare(ctx, adapter.PrepareRequest{
		ViewID:     "view-copied-enotdir",
		WorkerID:   "worker-copied-enotdir",
		BackingDir: filepath.Join(fx.baseDir, "backing-copied-enotdir"),
		RuntimeDir: filepath.Join(fx.baseDir, "runtime"),
		Grants: []adapter.RootGrant{
			{RootID: "primary", Label: "primary", SourcePath: fx.trunkDir, IsPrimary: true},
		},
	})
	testutil.FailErr(t, "prepare copied view", err)
	defer func() { _, _ = eagerAdp.Release(context.Background(), copiedView.ViewID) }()

	manifest := checkpoint.Manifest{
		WorkerID: "worker-copied-enotdir",
		Entries: []checkpoint.ManifestEntry{
			{
				Path:    layeredfs.QualifiedPath{RootID: "primary", Rel: "now_file/child.txt"},
				Kind:    layeredfs.EntryAbsent,
				Deleted: true,
			},
			{
				Path:  layeredfs.QualifiedPath{RootID: "primary", Rel: "was_file"},
				Kind:  layeredfs.EntryDirectory,
				Final: layeredfs.ChangeFinalAttr{Mode: 0o755},
			},
		},
	}
	testutil.FailErr(t, "ApplyCheckpointToView on copied view with ENOTDIR delete and file-to-dir", fx.coord.ApplyCheckpointToView(ctx, copiedView, manifest))

	attr, err := copiedView.Core.Lstat(layeredfs.QualifiedPath{RootID: "primary", Rel: "was_file"})
	testutil.FailErr(t, "core Lstat was_file", err)
	if attr.Kind != layeredfs.EntryDirectory {
		t.Fatalf("was_file core kind = %v, want EntryDirectory", attr.Kind)
	}
	matInfo, err := os.Lstat(filepath.Join(copiedView.Roots[0].WorkspacePath, "was_file"))
	testutil.FailErr(t, "materialized Lstat was_file", err)
	if !matInfo.IsDir() {
		t.Fatalf("was_file materialized mode = %v, want directory", matInfo.Mode())
	}

	// On a mounted view (no materialized path), a non-directory parent blocker must fail with the path.
	mountedView, err := fx.mountedAdp.Prepare(ctx, adapter.PrepareRequest{
		ViewID:     "view-mounted-parent-nondir",
		WorkerID:   "worker-mounted-parent-nondir",
		BackingDir: filepath.Join(fx.baseDir, "backing-mounted-parent-nondir"),
		RuntimeDir: filepath.Join(fx.baseDir, "runtime"),
		Grants: []adapter.RootGrant{
			{RootID: "primary", Label: "primary", SourcePath: fx.trunkDir, IsPrimary: true},
		},
	})
	testutil.FailErr(t, "prepare mounted view", err)
	defer func() { _, _ = fx.mountedAdp.Release(context.Background(), mountedView.ViewID) }()

	err = fx.coord.ApplyCheckpointToView(ctx, mountedView, checkpoint.Manifest{
		WorkerID: "worker-mounted-parent-nondir",
		Entries: []checkpoint.ManifestEntry{
			{
				Path:  layeredfs.QualifiedPath{RootID: "primary", Rel: "now_file/nested_dir"},
				Kind:  layeredfs.EntryDirectory,
				Final: layeredfs.ChangeFinalAttr{Mode: 0o755},
			},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "now_file") {
		t.Fatalf("ApplyCheckpointToView mounted view with file parent = %v, want error naming now_file", err)
	}
}

func TestPrepareStackedWorkerViewAbortReleasesGitViewWithUncanceledContext(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()

	parentView, err := fx.mountedAdp.Prepare(ctx, fx.prepareRequest("view-stack-abort-parent"))
	testutil.FailErr(t, "prepare parent view", err)
	defer func() { _, _ = fx.mountedAdp.Release(context.Background(), parentView.ViewID) }()

	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core:             parentView.Core,
		Store:            fx.cpStore,
		WorkerID:         "worker-stack-abort-parent",
		TaskID:           "task-stack-abort",
		ProjectID:        "proj-stack-abort",
		SourceGeneration: "gen-1",
		SelectedRoots:    []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
	})
	testutil.FailErr(t, "NewPublisher", err)
	_, err = pub.Publish(ctx, checkpoint.PublishRequest{
		CheckpointID: "cp-stack-abort-parent",
		PrivateGit: checkpoint.PrivateGitSnapshot{
			// Invalid HeadRef triggers failure inside applyPrivateGitSnapshotToView so abort runs.
			HeadRef: "refs/heads/invalid..branch",
		},
	})
	testutil.FailErr(t, "Publish parent checkpoint", err)

	reqCtx, cancel := context.WithCancel(ctx)
	var releaseCalled bool
	var releaseCtxErr error
	const childViewID = "view-stack-abort-child"

	_, err = fx.coord.PrepareStackedWorkerView(reqCtx, recovery.StackedViewRequest{
		ChildWorkerID:      "worker-stack-abort-child",
		ChildViewID:        childViewID,
		TaskID:             "task-stack-abort",
		ProjectID:          "proj-stack-abort",
		ParentCheckpointID: "cp-stack-abort-parent",
		AdapterID:          fx.mountedAdp.ID(),
		Prepare: func(pCtx context.Context, parents recovery.StackedParents) (*adapter.PreparedView, error) {
			v, pErr := prepareStackedOver(fx.mountedAdp, fx.prepareRequest(childViewID), "worker-stack-abort-child", fx.gitMgr)(pCtx, parents)
			if pErr != nil {
				return nil, pErr
			}
			// Cancel caller context before applyPrivateGitSnapshotToView fails so abort runs with a canceled ctx.
			cancel()
			return v, nil
		},
		Release: func(rCtx context.Context, v *adapter.PreparedView) error {
			releaseCalled = true
			releaseCtxErr = rCtx.Err()
			_, relErr := fx.mountedAdp.Release(rCtx, v.ViewID)
			return relErr
		},
	})
	if err == nil {
		t.Fatal("PrepareStackedWorkerView unexpectedly succeeded with invalid HeadRef")
	}
	if !releaseCalled {
		t.Fatal("abort did not call req.Release")
	}
	if releaseCtxErr != nil {
		t.Fatalf("abort passed canceled context to req.Release: %v", releaseCtxErr)
	}
	if _, ok := fx.gitMgr.RepoMetrics(childViewID, "."); ok {
		t.Fatalf("abort leaked view %q in GitManager", childViewID)
	}
}
