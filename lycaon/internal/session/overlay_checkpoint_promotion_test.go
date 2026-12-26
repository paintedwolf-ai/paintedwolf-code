package session_test

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOverlayChangedPathsAndDivergenceFromPublishedCheckpoint(t *testing.T) {
	primary, overlay := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "write primary", os.WriteFile(filepath.Join(primary, "checkpointed.go"), []byte("package p\n// v1\n"), 0o644))
	testutil.FailErr(t, "write deleted", os.WriteFile(filepath.Join(primary, "deleted.go"), []byte("package p\n// del\n"), 0o644))
	store, bindCheckpoint := recoveryStoreFor(t, overlay, primary)
	core, err := layeredfs.New(layeredfs.Config{
		ViewID: "view-session-cp", BackingDir: t.TempDir(),
		Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}},
	})
	testutil.FailErr(t, "New Core", err)
	defer func() { _ = core.ReleaseView() }()

	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "checkpointed.go"}, []byte("package p\n// v2\n"), 0o644)
	testutil.FailErr(t, "WriteFile checkpointed", err)
	testutil.FailErr(t, "Unlink deleted", core.Unlink(layeredfs.QualifiedPath{RootID: "primary", Rel: "deleted.go"}, false))
	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		WorkerID: "job-cp-session", TaskID: "job-cp-session", ProjectID: testdbseed.DefaultProjectID,
		SourceGeneration: "gen-1", Core: core, Store: store,
	})
	testutil.FailErr(t, "NewPublisher", err)
	_, err = pub.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: "chk-session-1", Trigger: checkpoint.TriggerWorkerCompletion})
	testutil.FailErr(t, "Publish", err)
	bindCheckpoint("chk-session-1")
	testutil.FailErr(t, "write uncheckpointed", os.WriteFile(filepath.Join(overlay, "uncheckpointed.go"), []byte("package p\n// dirty\n"), 0o644))

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	task := &api.WorkerTask{ID: "job-cp-session", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope}
	if !session.OverlayAwaitingPromote(t.Context(), task) {
		t.Fatal("expected OverlayAwaitingPromote true for published checkpoint")
	}
	changed := session.OverlayWorkspaceChangedPaths(t.Context(), task, nil, "")
	if len(changed) != 2 || changed[0] != "checkpointed.go" || changed[1] != "deleted.go" {
		t.Fatalf("OverlayWorkspaceChangedPaths = %v, want [checkpointed.go deleted.go]", changed)
	}
	div := session.OverlayWorkspaceDivergencePaths(task, nil)
	if len(div) != 2 || div[0] != "checkpointed.go" || div[1] != "deleted.go" {
		t.Fatalf("OverlayWorkspaceDivergencePaths = %v, want [checkpointed.go deleted.go]", div)
	}
}

func TestCheckpointRefImportValidatesReachableObjectsConflictsAndWorktreeGitdir(t *testing.T) {
	baseDir := t.TempDir()
	commonGit, worktreeGit, primary := filepath.Join(baseDir, "common-git"), filepath.Join(baseDir, "worktree-git"), filepath.Join(baseDir, "worktree")
	for _, d := range []string{filepath.Join(commonGit, "objects"), worktreeGit, primary} {
		testutil.FailErr(t, "MkdirAll", os.MkdirAll(d, 0o755))
	}
	testutil.FailErr(t, "write .git file", os.WriteFile(filepath.Join(primary, ".git"), []byte("gitdir: ../worktree-git\n"), 0o644))
	testutil.FailErr(t, "write commondir", os.WriteFile(filepath.Join(worktreeGit, "commondir"), []byte("../common-git\n"), 0o644))

	storeDir := filepath.Join(enginepaths.WorkerRecoveryRootUnder(baseDir), "checkpoints")
	_, err := checkpoint.NewStore(storeDir)
	testutil.FailErr(t, "NewStore", err)

	danglingOID := "1111111111111111111111111111111111111111"
	unauthImporter := func(ctx context.Context, _, worker string, git checkpoint.PrivateGitSnapshot) (map[string]string, error) {
		return checkpoint.ImportAndValidateCheckpointGitRefs(ctx, checkpoint.GitObjectSources{StoreDir: storeDir}, "chk-1", worker, git, map[string]string{"primary": primary}, "primary")
	}
	if _, err := unauthImporter(t.Context(), "tx-1", "w-1", checkpoint.PrivateGitSnapshot{Refs: map[string]string{"refs/heads/feat": danglingOID}}); !errors.Is(err, checkpoint.ErrUnauthorizedGitDir) {
		t.Fatalf("expected ErrUnauthorizedGitDir for external worktree gitdir without grant, got %v", err)
	}
	importer := func(ctx context.Context, _, worker string, git checkpoint.PrivateGitSnapshot) (map[string]string, error) {
		return checkpoint.ImportAndValidateCheckpointGitRefs(ctx, checkpoint.GitObjectSources{StoreDir: storeDir}, "chk-1", worker, git, map[string]string{"primary": primary}, "primary", worktreeGit, commonGit)
	}
	if _, err := importer(t.Context(), "tx-1", "w-1", checkpoint.PrivateGitSnapshot{Refs: map[string]string{"refs/heads/feat": danglingOID}}); err == nil {
		t.Fatal("expected error for dangling object OID, got nil")
	}
	if _, err := os.Stat(filepath.Join(commonGit, "refs", "lycaon", "workers", "w-1", "heads", "feat")); !os.IsNotExist(err) {
		t.Fatalf("dangling ref must not be written, stat err = %v", err)
	}

	objsDir := checkpoint.CheckpointGitObjectsDir(storeDir, "chk-1", "")
	blobOID, err := gittest.WriteLooseObject(objsDir, "blob", []byte("hello world\n"))
	testutil.FailErr(t, "write blob", err)
	blobRaw, _ := hex.DecodeString(blobOID)
	treeOID, err := gittest.WriteLooseObject(objsDir, "tree", append([]byte("100644 file.txt\x00"), blobRaw...))
	testutil.FailErr(t, "write tree", err)
	commitOID, err := gittest.WriteLooseObject(objsDir, "commit", []byte(fmt.Sprintf("tree %s\nauthor A <a@b.c> 1 +0000\ncommitter A <a@b.c> 1 +0000\n\nmsg\n", treeOID)))
	testutil.FailErr(t, "write commit", err)

	imported, err := importer(t.Context(), "tx-1", "w-1", checkpoint.PrivateGitSnapshot{Refs: map[string]string{"refs/heads/feat": commitOID}})
	testutil.FailErr(t, "valid ref import", err)
	if imported["refs/lycaon/workers/w-1/heads/feat"] != commitOID || imported["refs/lycaon/checkpoints/chk-1/heads/feat"] != commitOID {
		t.Fatalf("unexpected imported refs: %v", imported)
	}
	if _, err := importer(t.Context(), "tx-1", "w-1", checkpoint.PrivateGitSnapshot{Refs: map[string]string{"refs/heads/feat": commitOID}}); err != nil {
		t.Fatalf("same-OID retry failed: %v", err)
	}
	otherOID, err := gittest.WriteLooseObject(objsDir, "blob", []byte("other\n"))
	testutil.FailErr(t, "write other blob", err)
	if _, err := importer(t.Context(), "tx-1", "w-1", checkpoint.PrivateGitSnapshot{Refs: map[string]string{"refs/heads/feat": otherOID}}); !errors.Is(err, checkpoint.ErrCheckpointRefConflict) {
		t.Fatalf("conflicting OID err = %v, want ErrCheckpointRefConflict", err)
	}
}

func TestCheckpointPromotionRetryUnresolvedRootAndErrorPropagation(t *testing.T) {
	primary := t.TempDir()
	removedPath := filepath.Join(primary, "removed.txt")
	testutil.FailErr(t, "seed removed.txt", os.WriteFile(removedPath, []byte("old\n"), 0o644))

	overlay := t.TempDir()
	store, bindCheckpoint := recoveryStoreFor(t, overlay, primary)

	core, err := layeredfs.New(layeredfs.Config{
		ViewID: "view-retry", BackingDir: t.TempDir(),
		Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}},
	})
	testutil.FailErr(t, "New Core", err)
	defer func() { _ = core.ReleaseView() }()

	testutil.FailErr(t, "Unlink removed.txt", core.Unlink(layeredfs.QualifiedPath{RootID: "primary", Rel: "removed.txt"}, false))
	_, err = core.Mkdir(layeredfs.QualifiedPath{RootID: "primary", Rel: "sub"}, 0o755)
	testutil.FailErr(t, "Mkdir sub", err)
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "sub/added.sh"}, []byte("#!/bin/sh\n"), 0o755)
	testutil.FailErr(t, "WriteFile sub/added.sh", err)

	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		WorkerID: "job-retry", TaskID: "job-retry", ProjectID: testdbseed.DefaultProjectID,
		SourceGeneration: "gen-1", Core: core, Store: store,
	})
	testutil.FailErr(t, "NewPublisher", err)
	pubRes, err := pub.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: "chk-retry-1", Trigger: checkpoint.TriggerWorkerCompletion})
	testutil.FailErr(t, "Publish", err)
	bindCheckpoint("chk-retry-1")

	task := &api.WorkerTask{ID: "job-retry", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary"}
	badManifest := pubRes.Manifest
	badManifest.Entries = append([]checkpoint.ManifestEntry(nil), badManifest.Entries...)
	badManifest.Entries[0].Path.RootID = "unmapped-secondary"
	if _, _, err := session.TargetRootsForTaskCheckpoint(task, nil, badManifest); !errors.Is(err, layeredfs.ErrInvalidRoot) {
		t.Fatalf("TargetRootsForTaskCheckpoint unmapped root err = %v, want ErrInvalidRoot", err)
	}

	testutil.FailErr(t, "commit task checkpoint", commitTaskCheckpoint(t, task, nil, ""))
	if _, err := os.Stat(removedPath); !os.IsNotExist(err) {
		t.Fatalf("expected removed.txt to be deleted, stat err = %v", err)
	}

	// Recreate file at old deletion path after promotion completes; retry must NOT re-delete it.
	testutil.FailErr(t, "recreate removed.txt", os.WriteFile(removedPath, []byte("recreated post-promote\n"), 0o644))
	testutil.FailErr(t, "retry task checkpoint", commitTaskCheckpoint(t, task, nil, ""))
	if gotBytes, err := os.ReadFile(removedPath); err != nil || !strings.Contains(string(gotBytes), "recreated post-promote") {
		t.Fatalf("post-promotion recreated file was clobbered or unreadable: %q (%v)", string(gotBytes), err)
	}
}

func TestMultiRootCheckpointQualificationAndWorkspaceSync(t *testing.T) {
	primary, secondary, overlay := t.TempDir(), t.TempDir(), t.TempDir()
	testutil.FailErr(t, "seed secondary", os.WriteFile(filepath.Join(secondary, "mod.txt"), []byte("v1\n"), 0o644))
	store, bindCheckpoint := recoveryStoreFor(t, overlay, primary)

	core, err := layeredfs.New(layeredfs.Config{
		ViewID:     "view-multiroot-cp",
		BackingDir: t.TempDir(),
		Roots: []layeredfs.RootSpec{
			{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true},
			{ID: "root-sec", Label: "docs", TrunkPath: secondary},
		},
	})
	testutil.FailErr(t, "New Core", err)
	defer func() { _ = core.ReleaseView() }()

	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "root-sec", Rel: "mod.txt"}, []byte("v2\n"), 0o644)
	testutil.FailErr(t, "WriteFile secondary", err)

	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		WorkerID: "job-multi-cp", TaskID: "job-multi-cp", ProjectID: testdbseed.DefaultProjectID,
		SourceGeneration: "gen-1", Core: core, Store: store,
	})
	testutil.FailErr(t, "NewPublisher", err)
	_, err = pub.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: "chk-multi-1", Trigger: checkpoint.TriggerWorkerCompletion})
	testutil.FailErr(t, "Publish", err)
	bindCheckpoint("chk-multi-1")

	roots := []projectroot.RootRef{
		{ID: "primary", Label: "primary", Path: primary, IsPrimary: true},
		{ID: "root-sec", Label: "docs", Path: secondary},
	}
	if got := session.QualifyCheckpointPath(layeredfs.QualifiedPath{RootID: "root-sec", Rel: "mod.txt"}, roots); got != "@docs/mod.txt" {
		t.Fatalf("QualifyCheckpointPath = %q, want @docs/mod.txt", got)
	}

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	task := &api.WorkerTask{ID: "job-multi-cp", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope}
	changed := session.OverlayWorkspaceChangedPaths(t.Context(), task, roots, "")
	if len(changed) != 1 || changed[0] != "@docs/mod.txt" {
		t.Fatalf("OverlayWorkspaceChangedPaths = %v, want [@docs/mod.txt]", changed)
	}
	testutil.FailErr(t, "SyncTaskCheckpointToWorkspace", session.SyncTaskCheckpointToWorkspace(task, roots))
	secBranchDir, err := projectroot.BranchDirForID("root-sec")
	testutil.FailErr(t, "BranchDirForID", err)
	syncedPath := filepath.Join(overlay, secBranchDir, "mod.txt")
	if got, err := os.ReadFile(syncedPath); err != nil || string(got) != "v2\n" {
		t.Fatalf("synced secondary branch file = %q, err = %v", string(got), err)
	}
}

func publishCheckpointForSync(t *testing.T, overlay string, roots []layeredfs.RootSpec, mutate func(*layeredfs.Core)) {
	t.Helper()
	store, bindCheckpoint := recoveryStoreFor(t, overlay, roots[0].TrunkPath)
	core, err := layeredfs.New(layeredfs.Config{ViewID: "view-sync", BackingDir: t.TempDir(), Roots: roots})
	testutil.FailErr(t, "New Core", err)
	t.Cleanup(func() { _ = core.ReleaseView() })
	mutate(core)
	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{WorkerID: "job-sync", TaskID: "job-sync", ProjectID: testdbseed.DefaultProjectID, SourceGeneration: "gen-1", Core: core, Store: store})
	testutil.FailErr(t, "NewPublisher", err)
	_, err = pub.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: "chk-sync", Trigger: checkpoint.TriggerWorkerCompletion})
	testutil.FailErr(t, "Publish", err)
	bindCheckpoint("chk-sync")
}

func TestSyncTaskCheckpointBindsEntriesToTheBranchLayout(t *testing.T) {
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	write := func(t *testing.T, core *layeredfs.Core, rootID string) {
		t.Helper()
		_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: rootID, Rel: "a.txt"}, []byte("worker\n"), 0o644)
		testutil.FailErr(t, "worker write", err)
	}
	t.Run("single root is flat under its real id", func(t *testing.T) {
		primary, overlay := t.TempDir(), t.TempDir()
		publishCheckpointForSync(t, overlay, []layeredfs.RootSpec{{ID: "root-main", TrunkPath: primary, IsPrimary: true}}, func(core *layeredfs.Core) { write(t, core, "root-main") })
		task := &api.WorkerTask{ID: "job-sync", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope}
		roots := []projectroot.RootRef{{ID: "root-main", Label: "root-main", Path: primary, IsPrimary: true}}
		testutil.FailErr(t, "sync", session.SyncTaskCheckpointToWorkspace(task, roots))
		if got, err := os.ReadFile(filepath.Join(overlay, "a.txt")); err != nil || string(got) != "worker\n" {
			t.Fatalf("flat branch file = %q, %v", got, err)
		}
	})
	t.Run("the primary root's id lands in the primary branch directory", func(t *testing.T) {
		primary, secondary, overlay := t.TempDir(), t.TempDir(), t.TempDir()
		publishCheckpointForSync(t, overlay, []layeredfs.RootSpec{
			{ID: "root-main", TrunkPath: primary, IsPrimary: true},
			{ID: "root-sec", TrunkPath: secondary},
		}, func(core *layeredfs.Core) { write(t, core, "root-main") })
		task := &api.WorkerTask{ID: "job-sync", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "root-main", Scope: &scope}
		roots := []projectroot.RootRef{{ID: "root-main", Label: "root-main", Path: primary, IsPrimary: true}, {ID: "root-sec", Label: "root-sec", Path: secondary}}
		testutil.FailErr(t, "sync", session.SyncTaskCheckpointToWorkspace(task, roots))
		dir, err := projectroot.BranchDirForID("root-main")
		testutil.FailErr(t, "branch dir", err)
		if got, err := os.ReadFile(filepath.Join(overlay, dir, "a.txt")); err != nil || string(got) != "worker\n" {
			t.Fatalf("primary branch file = %q, %v", got, err)
		}
	})
	t.Run("deleted child beneath a replaced symlink stays confined", func(t *testing.T) {
		primary, overlay, outside := t.TempDir(), t.TempDir(), t.TempDir()
		testutil.FailErr(t, "seed lower dir", os.MkdirAll(filepath.Join(primary, "d"), 0o755))
		testutil.FailErr(t, "seed lower child", os.WriteFile(filepath.Join(primary, "d", "child.txt"), []byte("lower\n"), 0o644))
		victim := filepath.Join(outside, "child.txt")
		testutil.FailErr(t, "seed outside file", os.WriteFile(victim, []byte("outside\n"), 0o644))
		publishCheckpointForSync(t, overlay, []layeredfs.RootSpec{{ID: "primary", TrunkPath: primary, IsPrimary: true}}, func(core *layeredfs.Core) {
			qp := func(rel string) layeredfs.QualifiedPath { return layeredfs.QualifiedPath{RootID: "primary", Rel: rel} }
			testutil.FailErr(t, "remove lower child", core.Unlink(qp("d/child.txt"), false))
			testutil.FailErr(t, "remove lower dir", core.Unlink(qp("d"), true))
			_, err := core.Symlink(outside, qp("d"))
			testutil.FailErr(t, "replace with symlink", err)
		})
		task := &api.WorkerTask{ID: "job-sync", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope}
		for range 2 {
			testutil.FailErr(t, "sync", session.SyncTaskCheckpointToWorkspace(task, nil))
			if got, err := os.ReadFile(victim); err != nil || string(got) != "outside\n" {
				t.Fatalf("sync escaped the branch: %q, %v", got, err)
			}
		}
		if got, err := os.Readlink(filepath.Join(overlay, "d")); err != nil || got != outside {
			t.Fatalf("rehydrated symlink = %q, %v", got, err)
		}
	})
	t.Run("unknown root in a multi-root project refuses", func(t *testing.T) {
		primary, secondary, overlay := t.TempDir(), t.TempDir(), t.TempDir()
		publishCheckpointForSync(t, overlay, []layeredfs.RootSpec{{ID: "root-gone", TrunkPath: secondary}}, func(core *layeredfs.Core) { write(t, core, "root-gone") })
		task := &api.WorkerTask{ID: "job-sync", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope}
		roots := []projectroot.RootRef{{ID: "root-main", Label: "root-main", Path: primary, IsPrimary: true}, {ID: "root-sec", Label: "root-sec", Path: t.TempDir()}}
		if err := session.SyncTaskCheckpointToWorkspace(task, roots); !errors.Is(err, layeredfs.ErrInvalidRoot) {
			t.Fatalf("sync = %v, want ErrInvalidRoot", err)
		}
	})
}

// recoveryStoreFor opens a store at the recovery location and returns a function naming a published
// checkpoint as a branch's result, as completion does.
func recoveryStoreFor(t *testing.T, branch, source string) (*checkpoint.Store, func(checkpointID string)) {
	t.Helper()
	store, err := checkpoint.NewStore(filepath.Join(enginepaths.WorkerRecoveryRootUnder(t.TempDir()), "checkpoints"))
	testutil.FailErr(t, "open recovery checkpoint store", err)
	return store, func(checkpointID string) {
		t.Helper()
		meta := workspace.JobMeta{Roots: []workspace.JobMetaRoot{{ID: "primary", Label: "primary", Path: source, IsPrimary: true}}, SnapshotComplete: true}
		meta.LastPublishedCheckpointID, meta.CheckpointStoreDir = checkpointID, store.RootDir()
		testutil.FailErr(t, "record branch checkpoint", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(filepath.Clean(branch)), meta))
	}
}

// commitTaskCheckpoint runs a task's checkpoint promotion through a complete transaction.
func commitTaskCheckpoint(t *testing.T, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) error {
	t.Helper()
	txn, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "promotion"})
	testutil.FailErr(t, "begin transaction", err)
	if err := session.ApplyTaskCheckpoint(t.Context(), txn, task, roots, checkpointID, nil); err != nil {
		return err
	}
	return txn.Commit()
}

func TestCheckpointPromotionUsesBoundPreviewAfterNewPublication(t *testing.T) {
	for _, missing := range []bool{false, true} {
		name := "newer checkpoint"
		if missing {
			name = "missing reviewed checkpoint"
		}
		t.Run(name, func(t *testing.T) {

			primary, overlay := t.TempDir(), t.TempDir()
			store, bindCheckpoint := recoveryStoreFor(t, overlay, primary)
			core, err := layeredfs.New(layeredfs.Config{
				ViewID: "view-bound-preview", BackingDir: t.TempDir(),
				Roots: []layeredfs.RootSpec{{ID: "primary", TrunkPath: primary, IsPrimary: true}},
			})
			testutil.FailErr(t, "create checkpoint core", err)
			t.Cleanup(func() { _ = core.ReleaseView() })
			pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
				WorkerID: "job-bound-preview", TaskID: "job-bound-preview", ProjectID: testdbseed.DefaultProjectID,
				SourceGeneration: "gen-bound-preview", Core: core, Store: store,
			})
			testutil.FailErr(t, "create checkpoint publisher", err)
			path := layeredfs.QualifiedPath{RootID: "primary", Rel: "result.txt"}
			_, err = core.WriteFile(path, []byte("reviewed\n"), 0o644)
			testutil.FailErr(t, "write reviewed result", err)
			_, err = pub.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: "cp-reviewed", Trigger: checkpoint.TriggerWorkerCompletion})
			testutil.FailErr(t, "publish reviewed checkpoint", err)
			bindCheckpoint("cp-reviewed")
			task := &api.WorkerTask{ID: "job-bound-preview", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary"}
			_, manifest, promoter, ok, err := session.NewTaskCheckpointPromoter(task, nil, "")
			testutil.FailErr(t, "prepare reviewed checkpoint", err)
			if !ok {
				t.Fatal("published checkpoint was not selected")
			}
			preview, err := promoter.Preview(t.Context(), checkpoint.PreviewRequest{CheckpointID: manifest.CheckpointID})
			testutil.FailErr(t, "preview reviewed checkpoint", err)

			_, err = core.WriteFile(path, []byte("later\n"), 0o644)
			testutil.FailErr(t, "write later result", err)
			_, err = pub.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: "cp-later", Trigger: checkpoint.TriggerWorkerCompletion})
			testutil.FailErr(t, "publish later checkpoint", err)
			if missing {
				testutil.FailErr(t, "remove reviewed manifest", os.Remove(filepath.Join(store.RootDir(), "checkpoints", "cp-reviewed", "manifest.json")))
			}
			_, selected, _, ok, err := session.NewTaskCheckpointPromoter(task, nil, preview.CheckpointID)
			if missing {
				if !ok || !errors.Is(err, checkpoint.ErrCheckpointNotFound) {
					t.Fatalf("missing reviewed checkpoint fell back: selected=%q ok=%t err=%v", selected.CheckpointID, ok, err)
				}
				return
			}
			testutil.FailErr(t, "load bound checkpoint", err)
			if !ok || selected.CheckpointID != preview.CheckpointID {
				t.Fatalf("checkpoint changed after preview: selected=%q reviewed=%q", selected.CheckpointID, preview.CheckpointID)
			}
			testutil.FailErr(t, "commit reviewed checkpoint", commitTaskCheckpoint(t, task, nil, preview.CheckpointID))
			body, err := os.ReadFile(filepath.Join(primary, "result.txt"))
			testutil.FailErr(t, "read promoted result", err)
			if string(body) != "reviewed\n" {
				t.Fatalf("promoted unreviewed checkpoint bytes %q", body)
			}

		})
	}
}

func TestOverlayPromoteConsultsLayeredConsumerDivergenceWithoutFullBaseline(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "source")
	mountDir := filepath.Join(tmp, "mount")
	backingDir := filepath.Join(tmp, "backing")
	for _, d := range []string{srcDir, mountDir, backingDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	roots := []layeredfs.RootSpec{{ID: "code", Label: "code", TrunkPath: srcDir, IsPrimary: true}}
	core, err := layeredfs.New(layeredfs.Config{
		ViewID: "view-session-promote", BackingDir: backingDir, Roots: roots,
	})
	if err != nil {
		t.Fatalf("layeredfs.New: %v", err)
	}
	t.Cleanup(func() { _ = core.ReleaseView() })

	if _, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "code", Rel: "main.go"}, []byte("package main\n// edited\n"), 0o644); err != nil {
		t.Fatalf("WriteFile main.go: %v", err)
	}
	if _, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "code", Rel: "feature.go"}, []byte("package main\n"), 0o644); err != nil {
		t.Fatalf("WriteFile feature.go: %v", err)
	}

	eng, err := consumer.NewEngine(consumer.EngineConfig{
		ViewID:           "view-session-promote",
		Roots:            roots,
		MountedRootPaths: map[string]string{"code": mountDir},
		BackingDir:       backingDir,
		Core:             core,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { consumer.UnregisterEngine(eng) })

	task := &api.WorkerTask{
		ID:            "job-layered-promote",
		Scope:         &api.TaskScope{Mode: api.TaskScopeModeWrite},
		WorkspaceRoot: mountDir,
		WorkspacePath: srcDir,
		// WorkspaceBaselinePath intentionally empty to prove layered O(changed) divergence is used.
	}
	rootRefs := []projectroot.RootRef{{ID: "code", Label: "code", Path: srcDir, IsPrimary: true}}

	changed, err := session.InspectOverlayChanges(ctx, task, rootRefs, "")
	if err != nil {
		t.Fatalf("InspectOverlayChanges: %v", err)
	}
	want := []string{"feature.go", "main.go"}
	if !reflect.DeepEqual(changed, want) {
		t.Fatalf("InspectOverlayChanges = %v, want %v", changed, want)
	}

	div := session.OverlayWorkspaceDivergencePaths(task, rootRefs)
	if !reflect.DeepEqual(div, want) {
		t.Fatalf("OverlayWorkspaceDivergencePaths = %v, want %v", div, want)
	}
	if !session.OverlayAwaitingPromote(ctx, task) {
		t.Fatalf("expected OverlayAwaitingPromote=true when layered view has private changes")
	}
}

// A worker's rounds share one lane, whose record names only the latest
// checkpoint: each round's job still opens the checkpoint its round published.
func TestEachRoundOpensItsOwnCheckpointInASharedLane(t *testing.T) {
	primary, lane := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "write primary", os.WriteFile(filepath.Join(primary, "total.go"), []byte("v0\n"), 0o644))
	store, bindCheckpoint := recoveryStoreFor(t, lane, primary)
	core, err := layeredfs.New(layeredfs.Config{
		ViewID: "lane-view", BackingDir: t.TempDir(),
		Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}},
	})
	testutil.FailErr(t, "New Core", err)
	defer func() { _ = core.ReleaseView() }()
	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		WorkerID: "worker-1", TaskID: "job-1", ProjectID: testdbseed.DefaultProjectID, SourceGeneration: "gen-1", Core: core, Store: store,
	})
	testutil.FailErr(t, "NewPublisher", err)
	for i, id := range []string{"chk-round-1", "chk-round-2"} {
		_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "total.go"}, []byte(fmt.Sprintf("v%d\n", i+1)), 0o644)
		testutil.FailErr(t, "write round", err)
		_, err = pub.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: id, Trigger: checkpoint.TriggerWorkerCompletion})
		testutil.FailErr(t, "Publish "+id, err)
	}
	bindCheckpoint("chk-round-2")
	readErr := errors.New("round checkpoint read failed")
	session.SetRoundCheckpoints(func(jobID string) (string, bool, error) {
		if jobID == "job-unreadable" {
			return "", false, readErr
		}
		cp, ok := map[string]string{"job-1": "chk-round-1", "job-2": "chk-round-2"}[jobID]
		return cp, ok, nil
	})
	t.Cleanup(func() { session.SetRoundCheckpoints(nil) })
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	for job, want := range map[string]string{"job-1": "chk-round-1", "job-2": "chk-round-2", "job-roundless": "chk-round-2"} {
		task := &api.WorkerTask{ID: job, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkspaceRoot: lane, Scope: &scope}
		_, manifest, ok, err := session.OpenTaskCheckpointStore(task, "")
		testutil.FailErr(t, "open "+job, err)
		if !ok || manifest.CheckpointID != want {
			t.Fatalf("%s opened %q, want %q", job, manifest.CheckpointID, want)
		}
	}
	unreadable := &api.WorkerTask{ID: "job-unreadable", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkspaceRoot: lane, Scope: &scope}
	if _, manifest, _, err := session.OpenTaskCheckpointStore(unreadable, ""); !errors.Is(err, readErr) {
		t.Fatalf("unreadable round opened %q with err=%v, want %v", manifest.CheckpointID, err, readErr)
	}
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}
	if err := session.RevalidateTaskCheckpointPreview(t.Context(), unreadable, roots, &checkpoint.PromotionPreview{CheckpointID: "chk-round-1"}); !errors.Is(err, readErr) {
		t.Fatalf("revalidate unreadable round err=%v, want %v", err, readErr)
	}
}

// A round whose own checkpoint A is lost keeps its unreadable mark when the round
// lookup fails: the store is asked once, an error is returned, and the folder's
// newer checkpoint B is not opened or substituted.
func TestOpenTaskCheckpointStoreFailedRoundLookupKeepsUnreadableMark(t *testing.T) {
	primary, lane := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "write primary", os.WriteFile(filepath.Join(primary, "total.go"), []byte("v0\n"), 0o644))
	store, bindCheckpoint := recoveryStoreFor(t, lane, primary)
	publishNamedCheckpoint(t, store, bindCheckpoint, primary, "chk-round-b", func(core *layeredfs.Core) {
		_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "total.go"}, []byte("vB\n"), 0o644)
		testutil.FailErr(t, "write B", err)
	})
	// Folder now points at B; checkpoint A was never stored (lost).
	readErr := errors.New("round checkpoint lookup failed")
	var failLookup bool
	var lookups int
	session.SetRoundCheckpoints(func(jobID string) (string, bool, error) {
		lookups++
		if failLookup {
			return "", false, readErr
		}
		if jobID == "job-a" {
			return "chk-round-a", true, nil
		}
		return "", false, nil
	})
	t.Cleanup(func() { session.SetRoundCheckpoints(nil) })

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	taskA := &api.WorkerTask{ID: "job-a", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkspaceRoot: lane, Scope: &scope}

	// Opening job-a with lost checkpoint A sets the unreadable mark and asks once.
	lookups = 0
	var unreadableErr *session.ResultUnreadableError
	if _, manifest, _, err := session.OpenTaskCheckpointStore(taskA, ""); !errors.As(err, &unreadableErr) || !errors.Is(err, checkpoint.ErrCheckpointNotFound) {
		t.Fatalf("lost checkpoint A opened %q with err=%v, want ResultUnreadableError(ErrCheckpointNotFound)", manifest.CheckpointID, err)
	}
	if lookups != 1 {
		t.Fatalf("first open performed %d round lookups, want 1", lookups)
	}
	if !session.ResultUnreadable(taskA.ID) {
		t.Fatal("ResultUnreadable(job-a) = false after missing checkpoint A, want true")
	}

	// Now the round lookup fails once: must return the lookup error, keep the
	// unreadable mark, ask once, and never substitute or open folder checkpoint B.
	failLookup = true
	lookups = 0
	if _, manifest, _, err := session.OpenTaskCheckpointStore(taskA, ""); !errors.Is(err, readErr) || manifest.CheckpointID != "" {
		t.Fatalf("failed lookup opened %q with err=%v, want empty manifest and %v", manifest.CheckpointID, err, readErr)
	}
	if lookups != 1 {
		t.Fatalf("failed lookup performed %d round lookups, want 1", lookups)
	}
	if !session.ResultUnreadable(taskA.ID) {
		t.Fatal("failed round lookup cleared ResultUnreadable(job-a), want mark preserved")
	}

	// A failed lookup on a job without the mark neither sets it nor opens B.
	fresh := &api.WorkerTask{ID: "job-fresh-lookup-fail", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkspaceRoot: lane, Scope: &scope}
	lookups = 0
	if _, manifest, _, err := session.OpenTaskCheckpointStore(fresh, ""); !errors.Is(err, readErr) || manifest.CheckpointID != "" {
		t.Fatalf("fresh failed lookup opened %q with err=%v, want empty manifest and %v", manifest.CheckpointID, err, readErr)
	}
	if lookups != 1 {
		t.Fatalf("fresh failed lookup performed %d round lookups, want 1", lookups)
	}
	if session.ResultUnreadable(fresh.ID) {
		t.Fatal("failed round lookup set ResultUnreadable on fresh job, want false")
	}
}

// The primary root is the one the project marks primary, wherever its id sorts.
func TestCheckpointTargetsNameThePrimaryRootByIdentity(t *testing.T) {
	roots := []projectroot.RootRef{
		{ID: "a-docs", Label: "docs", Path: "/p/docs"},
		{ID: "z-app", Label: "app", Path: "/p/app", IsPrimary: true},
	}
	manifest := checkpoint.Manifest{Entries: []checkpoint.ManifestEntry{{Path: layeredfs.QualifiedPath{RootID: "a-docs", Rel: "x"}}}}
	targets, primary, err := session.TargetRootsForTaskCheckpoint(&api.WorkerTask{}, roots, manifest)
	if err != nil || primary != "z-app" || targets["z-app"] != "/p/app" || targets["a-docs"] != "/p/docs" || len(targets) != 2 {
		t.Fatalf("targets=%v primary=%q err=%v", targets, primary, err)
	}
	for _, alias := range []string{"primary", "root-0", ""} {
		manifest.Entries[0].Path.RootID = alias
		if _, _, err := session.TargetRootsForTaskCheckpoint(&api.WorkerTask{}, roots, manifest); !errors.Is(err, layeredfs.ErrInvalidRoot) {
			t.Errorf("alias %q resolved: %v", alias, err)
		}
	}
	if _, _, err := session.TargetRootsForTaskCheckpoint(&api.WorkerTask{}, nil, checkpoint.Manifest{}); !errors.Is(err, layeredfs.ErrInvalidRoot) {
		t.Errorf("a task with no roots and no root id resolved: %v", err)
	}
}

func publishNamedCheckpoint(
	t *testing.T,
	store *checkpoint.Store,
	bind func(string),
	primary string,
	checkpointID string,
	mutate func(*layeredfs.Core),
) checkpoint.Manifest {
	t.Helper()
	core, err := layeredfs.New(layeredfs.Config{
		ViewID:     "view-" + checkpointID,
		BackingDir: t.TempDir(),
		Roots:      []layeredfs.RootSpec{{ID: "primary", TrunkPath: primary, IsPrimary: true}},
	})
	testutil.FailErr(t, "New Core", err)
	t.Cleanup(func() { _ = core.ReleaseView() })
	mutate(core)
	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		WorkerID:         "job-mark",
		TaskID:           "job-mark",
		ProjectID:        testdbseed.DefaultProjectID,
		SourceGeneration: "gen-1",
		Core:             core,
		Store:            store,
	})
	testutil.FailErr(t, "NewPublisher", err)
	res, err := pub.Publish(t.Context(), checkpoint.PublishRequest{
		CheckpointID: checkpointID,
		Trigger:      checkpoint.TriggerWorkerCompletion,
	})
	testutil.FailErr(t, "Publish "+checkpointID, err)
	bind(checkpointID)
	return res.Manifest
}

func setApplyManifestEntryHook(fn func(*checkpoint.Store, string, checkpoint.ManifestEntry, func() error) error) func() {
	var ptr *func(*checkpoint.Store, string, checkpoint.ManifestEntry, func() error) error
	if fn != nil {
		ptr = &fn
	}
	prev := session.ApplyManifestEntryHookForTest.Swap(ptr)
	return func() { session.ApplyManifestEntryHookForTest.Store(prev) }
}

func countAppliedEntries(t *testing.T) *atomic.Int64 {
	t.Helper()
	var applied atomic.Int64
	restore := setApplyManifestEntryHook(func(_ *checkpoint.Store, _ string, _ checkpoint.ManifestEntry, apply func() error) error {
		applied.Add(1)
		return apply()
	})
	t.Cleanup(restore)
	return &applied
}

func TestSyncTaskCheckpointSkipsWhenMarkedAndRebuildsAfterClear(t *testing.T) {
	primary, overlay := t.TempDir(), t.TempDir()
	store, bind := recoveryStoreFor(t, overlay, primary)
	manifest := publishNamedCheckpoint(t, store, bind, primary, "chk-a", func(core *layeredfs.Core) {
		_, err := core.Mkdir(layeredfs.QualifiedPath{RootID: "primary", Rel: "dir"}, 0o755)
		testutil.FailErr(t, "mkdir dir", err)
		for i := range 5 {
			rel := fmt.Sprintf("dir/f%d.txt", i)
			_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: rel}, []byte(fmt.Sprintf("v-%d\n", i)), 0o644)
			testutil.FailErr(t, "write "+rel, err)
		}
	})
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	task := &api.WorkerTask{
		ID: "job-mark", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope,
	}
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}

	applied := countAppliedEntries(t)
	testutil.FailErr(t, "first sync", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("first sync applied %d entries, want %d", got, len(manifest.Entries))
	}
	if !session.WorkspaceAtCheckpointForTest(task, "chk-a") {
		t.Fatal("WorkspaceAtCheckpoint = false after successful sync")
	}

	applied.Store(0)
	testutil.FailErr(t, "second sync", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != 0 {
		t.Fatalf("marked sync applied %d entries, want 0", got)
	}

	testutil.FailErr(t, "clear mark", session.ClearWorkspaceCheckpointMark(task))
	if session.WorkspaceAtCheckpointForTest(task, "chk-a") {
		t.Fatal("WorkspaceAtCheckpoint = true after ClearWorkspaceCheckpointMark")
	}

	applied.Store(0)
	testutil.FailErr(t, "sync after clear", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("sync after clear applied %d entries, want %d", got, len(manifest.Entries))
	}

	applied.Store(0)
	testutil.FailErr(t, "sync after remark", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != 0 {
		t.Fatalf("sync after remark applied %d entries, want 0", got)
	}
}

func TestSyncTaskCheckpointRebuildsWhenWorkspaceRemovedOrRecreatedAtSamePath(t *testing.T) {
	primary := t.TempDir()
	overlay := filepath.Join(t.TempDir(), "ws-same-path")
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlay, 0o755))
	store, bind := recoveryStoreFor(t, overlay, primary)
	manifest := publishNamedCheckpoint(t, store, bind, primary, "chk-recreate", func(core *layeredfs.Core) {
		_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "a.txt"}, []byte("exact-a\n"), 0o644)
		testutil.FailErr(t, "write a.txt", err)
		_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"}, []byte("exact-b\n"), 0o644)
		testutil.FailErr(t, "write b.txt", err)
	})
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	task := &api.WorkerTask{
		ID: "job-mark", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope,
	}
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}

	applied := countAppliedEntries(t)
	testutil.FailErr(t, "initial sync", session.SyncTaskCheckpointToWorkspace(task, roots))
	if !session.WorkspaceAtCheckpointForTest(task, "chk-recreate") {
		t.Fatal("expected mark after initial sync")
	}

	// Case 1: workspace directory removed behind host's back.
	testutil.FailErr(t, "remove workspace", os.RemoveAll(overlay))
	if session.WorkspaceAtCheckpointForTest(task, "chk-recreate") {
		t.Fatal("WorkspaceAtCheckpoint = true after workspace removal")
	}
	applied.Store(0)
	testutil.FailErr(t, "rebuild after removal", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("rebuild after removal applied %d entries, want %d", got, len(manifest.Entries))
	}

	// Case 2: workspace directory removed and recreated empty at the exact same path.
	testutil.FailErr(t, "remove workspace for recreate", os.RemoveAll(overlay))
	testutil.FailErr(t, "recreate empty workspace at same path", os.MkdirAll(overlay, 0o755))
	if session.WorkspaceAtCheckpointForTest(task, "chk-recreate") {
		t.Fatal("WorkspaceAtCheckpoint = true after workspace directory recreated at same path")
	}
	applied.Store(0)
	testutil.FailErr(t, "rebuild after recreate", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("rebuild after recreate applied %d entries, want %d", got, len(manifest.Entries))
	}
	if raw, err := os.ReadFile(filepath.Join(overlay, "a.txt")); err != nil || string(raw) != "exact-a\n" {
		t.Fatalf("a.txt after recreate rebuild = %q, %v", raw, err)
	}

	// Case 3: workspace directory removed and recreated with stale/decoy files at the exact same path.
	testutil.FailErr(t, "remove workspace for decoy", os.RemoveAll(overlay))
	testutil.FailErr(t, "recreate workspace for decoy", os.MkdirAll(overlay, 0o755))
	testutil.FailErr(t, "write decoy a.txt", os.WriteFile(filepath.Join(overlay, "a.txt"), []byte("stale-decoy\n"), 0o644))
	if session.WorkspaceAtCheckpointForTest(task, "chk-recreate") {
		t.Fatal("WorkspaceAtCheckpoint = true after workspace recreated with decoy content")
	}
	applied.Store(0)
	testutil.FailErr(t, "rebuild after decoy recreate", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("rebuild after decoy recreate applied %d entries, want %d", got, len(manifest.Entries))
	}
	if raw, err := os.ReadFile(filepath.Join(overlay, "a.txt")); err != nil || string(raw) != "exact-a\n" {
		t.Fatalf("a.txt after decoy rebuild = %q, %v", raw, err)
	}
	// Following sync should skip again.
	applied.Store(0)
	testutil.FailErr(t, "skip after rebuild", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != 0 {
		t.Fatalf("sync after rebuild applied %d entries, want 0", got)
	}
}

func TestSyncTaskCheckpointInterruptedSwitchABForcesRebuildForA(t *testing.T) {
	primary := t.TempDir()
	overlay := filepath.Join(t.TempDir(), "ws-switch")
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlay, 0o755))
	store, bind := recoveryStoreFor(t, overlay, primary)

	manifestA := publishNamedCheckpoint(t, store, bind, primary, "chk-A", func(core *layeredfs.Core) {
		for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
			_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: name}, []byte("from-A:"+name+"\n"), 0o644)
			testutil.FailErr(t, "write A "+name, err)
		}
	})
	_ = publishNamedCheckpoint(t, store, bind, primary, "chk-B", func(core *layeredfs.Core) {
		for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
			_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: name}, []byte("from-B:"+name+"\n"), 0o644)
			testutil.FailErr(t, "write B "+name, err)
		}
	})

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	task := &api.WorkerTask{
		ID: "job-mark", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope,
	}
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}

	// Establish workspace cleanly at checkpoint A and verify it is marked.
	bind("chk-A")
	testutil.FailErr(t, "sync A", session.SyncTaskCheckpointToWorkspace(task, roots))
	if !session.WorkspaceAtCheckpointForTest(task, "chk-A") {
		t.Fatal("expected workspace marked at chk-A")
	}

	// Switch to checkpoint B, letting the first entry mutate the workspace before failing partway.
	bind("chk-B")
	errPartial := errors.New("injected partial sync failure")
	var mutatedEntries atomic.Int64
	restoreFail := setApplyManifestEntryHook(func(_ *checkpoint.Store, _ string, _ checkpoint.ManifestEntry, apply func() error) error {
		n := mutatedEntries.Add(1)
		if n == 1 {
			return apply()
		}
		return errPartial
	})
	err := session.SyncTaskCheckpointToWorkspace(task, roots)
	restoreFail()
	if !errors.Is(err, errPartial) {
		t.Fatalf("switch A->B error = %v, want %v", err, errPartial)
	}
	if mutatedEntries.Load() < 2 {
		t.Fatalf("expected partial mutation before failure, saw %d calls", mutatedEntries.Load())
	}

	// Neither A nor B may be trusted as marked after an interrupted A->B sync.
	bind("chk-A")
	if session.WorkspaceAtCheckpointForTest(task, "chk-A") {
		t.Fatal("stale mark for chk-A survived interrupted A->B sync")
	}
	bind("chk-B")
	if session.WorkspaceAtCheckpointForTest(task, "chk-B") {
		t.Fatal("partial sync for chk-B erroneously marked workspace at chk-B")
	}

	// A later request for A MUST force a full rebuild and restore exact checkpoint A bytes.
	bind("chk-A")
	applied := countAppliedEntries(t)
	testutil.FailErr(t, "rebuild A after failed B", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != int64(len(manifestA.Entries)) {
		t.Fatalf("request for A after interrupted A->B applied %d entries, want full rebuild %d", got, len(manifestA.Entries))
	}
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		got, err := os.ReadFile(filepath.Join(overlay, name))
		testutil.FailErr(t, "read "+name, err)
		want := "from-A:" + name + "\n"
		if string(got) != want {
			t.Fatalf("%s after rebuild A = %q, want %q", name, got, want)
		}
	}
	// Once rebuilt cleanly, subsequent A sync skips.
	applied.Store(0)
	testutil.FailErr(t, "subsequent A sync", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != 0 {
		t.Fatalf("subsequent A sync applied %d entries, want 0", got)
	}
}

func TestSyncTaskCheckpointConcurrentAccessSerializesMarkAndSync(t *testing.T) {
	primary := t.TempDir()
	overlay := filepath.Join(t.TempDir(), "ws-concurrent")
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlay, 0o755))
	store, bind := recoveryStoreFor(t, overlay, primary)

	_ = publishNamedCheckpoint(t, store, bind, primary, "chk-conc-A", func(core *layeredfs.Core) {
		_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "shared.txt"}, []byte("conc-A\n"), 0o644)
		testutil.FailErr(t, "write conc-A", err)
	})
	_ = publishNamedCheckpoint(t, store, bind, primary, "chk-conc-B", func(core *layeredfs.Core) {
		_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "shared.txt"}, []byte("conc-B\n"), 0o644)
		testutil.FailErr(t, "write conc-B", err)
	})
	bind("chk-conc-A")

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	task := &api.WorkerTask{
		ID: "job-mark", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope,
	}
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 10 {
				if id%3 == 0 {
					if err := session.ClearWorkspaceCheckpointMark(task); err != nil {
						t.Errorf("concurrent clear: %v", err)
					}
				}
				_ = session.WorkspaceAtCheckpointForTest(task, "chk-conc-A")
				if err := session.SyncTaskCheckpointToWorkspace(task, roots); err != nil {
					t.Errorf("concurrent sync: %v", err)
				}
			}
		}(i)
	}
	wg.Wait()

	testutil.FailErr(t, "final sync", session.SyncTaskCheckpointToWorkspace(task, roots))
	if raw, err := os.ReadFile(filepath.Join(overlay, "shared.txt")); err != nil || string(raw) != "conc-A\n" {
		t.Fatalf("shared.txt after concurrent sync = %q, %v", raw, err)
	}
	if !session.WorkspaceAtCheckpointForTest(task, "chk-conc-A") {
		t.Fatal("expected workspace cleanly marked at chk-conc-A after concurrent sync")
	}
}

func TestSyncTaskCheckpointRestartInvalidatesSurvivingWorkspaceWithMutatedNonAnchorFile(t *testing.T) {
	primary := t.TempDir()
	overlay := filepath.Join(t.TempDir(), "ws-restart")
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlay, 0o755))
	store, bind := recoveryStoreFor(t, overlay, primary)

	manifest := publishNamedCheckpoint(t, store, bind, primary, "chk-restart", func(core *layeredfs.Core) {
		_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "anchor.txt"}, []byte("anchor-v1\n"), 0o644)
		testutil.FailErr(t, "write anchor", err)
		_, err = core.Mkdir(layeredfs.QualifiedPath{RootID: "primary", Rel: "nested"}, 0o755)
		testutil.FailErr(t, "mkdir nested", err)
		_, err = core.Mkdir(layeredfs.QualifiedPath{RootID: "primary", Rel: "nested/sub"}, 0o755)
		testutil.FailErr(t, "mkdir nested/sub", err)
		_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "nested/sub/non-anchor.txt"}, []byte("nested-exact\n"), 0o644)
		testutil.FailErr(t, "write nested", err)
	})
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	task := &api.WorkerTask{
		ID: "job-mark", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope,
	}
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}

	applied := countAppliedEntries(t)
	testutil.FailErr(t, "initial sync", session.SyncTaskCheckpointToWorkspace(task, roots))
	if !session.WorkspaceAtCheckpointForTest(task, "chk-restart") {
		t.Fatal("expected workspace marked before restart")
	}

	// Simulate engine restart while workspace directory, anchor file, and on-disk mark all survive,
	// and a nested non-anchor file is mutated in-place while the process is down.
	session.SimulateEngineRestartForTest()
	nestedPath := filepath.Join(overlay, "nested", "sub", "non-anchor.txt")
	testutil.FailErr(t, "mutate nested non-anchor while down", os.WriteFile(nestedPath, []byte("corrupt-while-down\n"), 0o644))

	if session.WorkspaceAtCheckpointForTest(task, "chk-restart") {
		t.Fatal("WorkspaceAtCheckpoint = true across engine restart")
	}

	applied.Store(0)
	testutil.FailErr(t, "sync after restart", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("sync after restart applied %d entries, want full rebuild %d", got, len(manifest.Entries))
	}
	if raw, err := os.ReadFile(nestedPath); err != nil || string(raw) != "nested-exact\n" {
		t.Fatalf("nested non-anchor after restart rebuild = %q, %v", raw, err)
	}

	applied.Store(0)
	testutil.FailErr(t, "second sync after restart", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != 0 {
		t.Fatalf("second sync after restart applied %d entries, want 0", got)
	}
}

func TestSyncTaskCheckpointRefusesMutationOnNonENOENTInvalidationFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
	primary := t.TempDir()
	overlay := filepath.Join(t.TempDir(), "ws-inval-err")
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlay, 0o755))
	store, bind := recoveryStoreFor(t, overlay, primary)

	manifestA := publishNamedCheckpoint(t, store, bind, primary, "chk-inval-A", func(core *layeredfs.Core) {
		_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "file.txt"}, []byte("from-A\n"), 0o644)
		testutil.FailErr(t, "write A", err)
	})
	_ = publishNamedCheckpoint(t, store, bind, primary, "chk-inval-B", func(core *layeredfs.Core) {
		_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "file.txt"}, []byte("from-B\n"), 0o644)
		testutil.FailErr(t, "write B", err)
	})

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	task := &api.WorkerTask{
		ID: "job-mark", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope,
	}
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}

	bind("chk-inval-A")
	testutil.FailErr(t, "sync A", session.SyncTaskCheckpointToWorkspace(task, roots))
	if !session.WorkspaceAtCheckpointForTest(task, "chk-inval-A") {
		t.Fatal("expected mark at chk-inval-A")
	}

	// Make the mark directory read-only so os.Remove returns a non-ENOENT permission error.
	markPath := session.WorkspaceCheckpointMarkPathForTest(task)
	markDir := filepath.Dir(markPath)
	testutil.FailErr(t, "chmod mark dir read-only", os.Chmod(markDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(markDir, 0o700) })

	// Switching to B must fail before mutating any workspace file.
	bind("chk-inval-B")
	applied := countAppliedEntries(t)
	if err := session.SyncTaskCheckpointToWorkspace(task, roots); err == nil {
		t.Fatal("expected SyncTaskCheckpointToWorkspace to fail on non-ENOENT mark removal error")
	}
	if got := applied.Load(); got != 0 {
		t.Fatalf("sync mutated %d entries despite failed invalidation, want 0", got)
	}
	if raw, err := os.ReadFile(filepath.Join(overlay, "file.txt")); err != nil || string(raw) != "from-A\n" {
		t.Fatalf("workspace mutated despite failed invalidation: %q, %v", raw, err)
	}

	// The old mark A must also be immediately unusable (in-memory generation dropped).
	bind("chk-inval-A")
	if session.WorkspaceAtCheckpointForTest(task, "chk-inval-A") {
		t.Fatal("old mark remained usable after failed on-disk removal")
	}

	// Once permissions are restored, requesting A forces a full rebuild.
	testutil.FailErr(t, "restore mark dir perms", os.Chmod(markDir, 0o700))
	applied.Store(0)
	testutil.FailErr(t, "rebuild A after restore", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != int64(len(manifestA.Entries)) {
		t.Fatalf("rebuild A applied %d entries, want %d", got, len(manifestA.Entries))
	}
}

func TestCheckpointChoicesAffectOnlyTheNamedFile(t *testing.T) {
	roots := []projectroot.RootRef{{ID: "r", IsPrimary: true}, {ID: "s", Label: "other"}}
	var manifest checkpoint.Manifest
	for _, root := range roots {
		for _, name := range []string{"z", " z", "z ", " "} {
			q := layeredfs.QualifiedPath{RootID: root.ID, Rel: name}
			manifest.Entries = append(manifest.Entries, checkpoint.ManifestEntry{Path: q, Kind: layeredfs.EntryRegular})
		}
	}
	keep := layeredfs.QualifiedPath{RootID: "r", Rel: "z"}
	apply := layeredfs.QualifiedPath{RootID: "s", Rel: " "}
	blank := projectroot.BaselineDisplayPath(roots, apply.RootID, apply.Rel)
	if blank != "@other/ " {
		t.Fatalf("secondary blank displayed as %q", blank)
	}
	got := session.CheckpointResolutions(nil, manifest, roots, map[string]checkpoint.ConflictResolution{
		"z":   {Choice: checkpoint.ResolutionKeepTarget},
		blank: {Choice: checkpoint.ResolutionApplyWorker},
	})
	if len(got) != 2 || got[keep].Choice != checkpoint.ResolutionKeepTarget || got[apply].Choice != checkpoint.ResolutionApplyWorker {
		t.Fatalf("expected one decision per selected name, got %+v", got)
	}
}

func TestCheckpointPathRoundTrip(t *testing.T) {
	all := []projectroot.RootRef{{ID: "r", Label: "root", IsPrimary: true}, {ID: "s", Label: "other"}}
	for _, roots := range [][]projectroot.RootRef{all[:1], all} {
		displays := map[string]layeredfs.QualifiedPath{}
		for _, root := range roots {
			for _, folder := range []string{"", "@root/", "@ROOT/", "@other/", "@OTHER/", ".hidden/", " ./", ".../"} {
				for _, file := range []string{"a", " a", "a ", " ", "@root", "@OTHER", ".a"} {
					q := layeredfs.QualifiedPath{RootID: root.ID, Rel: folder + file}
					display := session.QualifyCheckpointPath(q, roots)
					got, rel, ok := projectroot.ParseBaselinePath(roots, display)
					if prev, found := displays[display]; found || !ok || got.ID != q.RootID || rel != q.Rel {
						t.Fatalf("%+v displayed as %q resolves to (%q, %q, %v), previous %+v", q, display, got.ID, rel, ok, prev)
					}
					displays[display] = q
				}
			}
		}
	}
	unknown := layeredfs.QualifiedPath{RootID: "absent", Rel: "@root/a"}
	if got := session.QualifyCheckpointPath(unknown, all); got != unknown.Rel {
		t.Fatalf("checkpoint from unknown root displayed as %q", got)
	}
}
