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
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOverlayChangedPathsAndDivergenceFromPublishedCheckpoint(t *testing.T) {
	primary, overlay := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "write primary", os.WriteFile(filepath.Join(primary, "checkpointed.go"), []byte("package p\n// v1\n"), 0o644))
	testutil.FailErr(t, "write deleted", os.WriteFile(filepath.Join(primary, "deleted.go"), []byte("package p\n// del\n"), 0o644))
	folders := testbaseline.Folders(t, overlay)
	store, bindCheckpoint := recoveryStoreFor(t, folders, checkpointRoots(primary))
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
	task := &api.WorkerTask{ID: "job-cp-session", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkerFolders: folders, WorkspaceRootID: "primary", Scope: &scope}
	if !session.OverlayAwaitingPromote(t.Context(), task) {
		t.Fatal("expected OverlayAwaitingPromote true for published checkpoint")
	}
	changed, inspectErr := session.InspectOverlayChanges(t.Context(), task, nil, "")
	testutil.FailErr(t, "inspect changes", inspectErr)
	if len(changed) != 2 || changed[0] != "checkpointed.go" || changed[1] != "deleted.go" {
		t.Fatalf("InspectOverlayChanges = %v, want [checkpointed.go deleted.go]", changed)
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
	folders := testbaseline.Folders(t, overlay)
	store, bindCheckpoint := recoveryStoreFor(t, folders, checkpointRoots(primary))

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

	task := &api.WorkerTask{ID: "job-retry", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkerFolders: folders, WorkspaceRootID: "primary"}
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

func TestMultiRootCheckpointQualificationAndLanding(t *testing.T) {
	primary, secondary, overlay := t.TempDir(), t.TempDir(), t.TempDir()
	testutil.FailErr(t, "seed secondary", os.WriteFile(filepath.Join(secondary, "mod.txt"), []byte("v1\n"), 0o644))
	folders := testbaseline.Folders(t, overlay)
	roots := append(checkpointRoots(primary), projectroot.RootRef{ID: "root-sec", Label: "docs", Path: secondary})
	store, bindCheckpoint := recoveryStoreFor(t, folders, roots)
	var specs []layeredfs.RootSpec
	for _, r := range roots {
		specs = append(specs, layeredfs.RootSpec{ID: r.ID, Label: r.Label, TrunkPath: r.Path, IsPrimary: r.IsPrimary})
	}
	core, err := layeredfs.New(layeredfs.Config{
		ViewID:     "view-multiroot-cp",
		BackingDir: t.TempDir(),
		Roots:      specs,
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

	if got := session.QualifyCheckpointPath(layeredfs.QualifiedPath{RootID: "root-sec", Rel: "mod.txt"}, roots); got != "@docs/mod.txt" {
		t.Fatalf("QualifyCheckpointPath = %q, want @docs/mod.txt", got)
	}

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	task := &api.WorkerTask{ID: "job-multi-cp", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkerFolders: folders, WorkspaceRootID: "primary", Scope: &scope}
	changed, inspectErr := session.InspectOverlayChanges(t.Context(), task, roots, "")
	testutil.FailErr(t, "inspect changes", inspectErr)
	if len(changed) != 1 || changed[0] != "@docs/mod.txt" {
		t.Fatalf("InspectOverlayChanges = %v, want [@docs/mod.txt]", changed)
	}
	if restored, err := session.InspectOverlayChanges(t.Context(), task, nil, ""); err != nil || !reflect.DeepEqual(restored, changed) {
		t.Fatalf("changes from restored layout = %v, %v", restored, err)
	}
	testutil.FailErr(t, "land secondary edit", commitTaskCheckpoint(t, task, roots, "chk-multi-1"))
	if got, err := os.ReadFile(filepath.Join(secondary, "mod.txt")); err != nil || string(got) != "v2\n" {
		t.Fatalf("secondary file = %q, err = %v", got, err)
	}
}

func checkpointRoots(primary string) []projectroot.RootRef {
	return []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}
}

func recoveryStoreFor(t *testing.T, folders api.WorkerFolders, roots []projectroot.RootRef) (*checkpoint.Store, func(checkpointID string)) {
	t.Helper()
	store, err := checkpoint.NewStore(filepath.Join(enginepaths.WorkerRecoveryRootUnder(folders.WorkspaceStateRoot), "checkpoints"))
	testutil.FailErr(t, "open recovery checkpoint store", err)
	return store, func(checkpointID string) {
		t.Helper()
		meta := workspace.JobMeta{SnapshotComplete: true}
		for _, r := range roots {
			meta.Roots = append(meta.Roots, workspace.JobMetaRoot{ID: r.ID, Label: r.Label, Path: r.Path, IsPrimary: r.IsPrimary})
		}
		meta.LastPublishedCheckpointID, meta.CheckpointStoreDir = checkpointID, store.RootDir()
		testutil.FailErr(t, "record branch checkpoint", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(filepath.Clean(folders.WorkspaceRoot)), meta))
	}
}

// commitTaskCheckpoint runs a task's checkpoint promotion through a complete transaction.
func commitTaskCheckpoint(t *testing.T, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) error {
	t.Helper()
	_, manifest, promoter, ok, err := session.NewTaskCheckpointPromoter(t.Context(), task, roots, checkpointID)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	preview, err := promoter.Preview(t.Context(), checkpoint.PreviewRequest{
		CheckpointID: manifest.CheckpointID, ExpectedWorkerID: manifest.WorkerID, ExpectedProjectID: task.ProjectID,
	})
	if err != nil {
		return err
	}
	txn, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "promotion"})
	testutil.FailErr(t, "begin transaction", err)
	if err := session.ApplyTaskCheckpoint(t.Context(), txn, task, roots, preview); err != nil {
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
			folders := testbaseline.Folders(t, overlay)
			store, bindCheckpoint := recoveryStoreFor(t, folders, checkpointRoots(primary))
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
			task := &api.WorkerTask{ID: "job-bound-preview", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkerFolders: folders, WorkspaceRootID: "primary"}
			_, manifest, promoter, ok, err := session.NewTaskCheckpointPromoter(t.Context(), task, nil, "")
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
			_, selected, _, ok, err := session.NewTaskCheckpointPromoter(t.Context(), task, nil, preview.CheckpointID)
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
		WorkerFolders: testbaseline.Folders(t, mountDir),
		WorkspacePath: srcDir,
		// WorkspaceBaselinePath intentionally empty to prove layered O(changed) divergence is used.
	}
	rootRefs := []projectroot.RootRef{{ID: "code", Label: "code", Path: srcDir, IsPrimary: true}}

	testutil.FailErr(t, "record mounted branch", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(mountDir), workspace.JobMeta{
		SnapshotComplete: true, Roots: []workspace.JobMetaRoot{{ID: "code", Label: "code", Path: srcDir, IsPrimary: true}},
	}))
	changed, err := session.InspectOverlayChanges(ctx, task, rootRefs, "")
	if err != nil {
		t.Fatalf("InspectOverlayChanges: %v", err)
	}
	want := []string{"feature.go", "main.go"}
	if !reflect.DeepEqual(changed, want) {
		t.Fatalf("InspectOverlayChanges = %v, want %v", changed, want)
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
	folders := testbaseline.Folders(t, lane)
	store, bindCheckpoint := recoveryStoreFor(t, folders, checkpointRoots(primary))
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
	session.SetRoundCheckpoints(func(_ context.Context, jobID string) (workerrecords.Round, bool, error) {
		if jobID == "job-unreadable" {
			return workerrecords.Round{}, false, readErr
		}
		cp, ok := map[string]string{"job-1": "chk-round-1", "job-2": "chk-round-2"}[jobID]
		return workerrecords.Round{JobID: jobID, CheckpointID: cp, SettledAt: "2026-01-01T00:00:00Z"}, ok, nil
	})
	t.Cleanup(func() { session.SetRoundCheckpoints(nil) })
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	for job, want := range map[string]string{"job-1": "chk-round-1", "job-2": "chk-round-2", "job-roundless": "chk-round-2"} {
		task := &api.WorkerTask{ID: job, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkerFolders: folders, Scope: &scope}
		_, manifest, ok, err := session.OpenTaskCheckpointStore(t.Context(), task, "")
		testutil.FailErr(t, "open "+job, err)
		if !ok || manifest.CheckpointID != want {
			t.Fatalf("%s opened %q, want %q", job, manifest.CheckpointID, want)
		}
	}
	unreadable := &api.WorkerTask{ID: "job-unreadable", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkerFolders: folders, Scope: &scope}
	if _, manifest, _, err := session.OpenTaskCheckpointStore(t.Context(), unreadable, ""); !errors.Is(err, readErr) {
		t.Fatalf("unreadable round opened %q with err=%v, want %v", manifest.CheckpointID, err, readErr)
	}
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}
	if err := session.RevalidateTaskCheckpointPreview(t.Context(), unreadable, roots, &checkpoint.PromotionPreview{CheckpointID: "chk-round-1"}); !errors.Is(err, readErr) {
		t.Fatalf("revalidate unreadable round err=%v, want %v", err, readErr)
	}
}

func publishNamedCheckpoint(
	t *testing.T,
	store *checkpoint.Store,
	bind func(string),
	primary string,
	checkpointID string,
	mutate func(*layeredfs.Core),
) {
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
	_, err = pub.Publish(t.Context(), checkpoint.PublishRequest{
		CheckpointID: checkpointID,
		Trigger:      checkpoint.TriggerWorkerCompletion,
	})
	testutil.FailErr(t, "Publish "+checkpointID, err)
	bind(checkpointID)
}

// A round whose own checkpoint A is lost keeps its unreadable mark when the round
// lookup fails: the store is asked once, an error is returned, and the folder's
// newer checkpoint B is not opened or substituted.
func TestOpenTaskCheckpointStoreFailedRoundLookupKeepsUnreadableMark(t *testing.T) {
	primary, lane := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "write primary", os.WriteFile(filepath.Join(primary, "total.go"), []byte("v0\n"), 0o644))
	folders := testbaseline.Folders(t, lane)
	store, bindCheckpoint := recoveryStoreFor(t, folders, checkpointRoots(primary))
	publishNamedCheckpoint(t, store, bindCheckpoint, primary, "chk-round-b", func(core *layeredfs.Core) {
		_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "total.go"}, []byte("vB\n"), 0o644)
		testutil.FailErr(t, "write B", err)
	})
	// Folder now points at B; checkpoint A was never stored (lost).
	readErr := errors.New("round checkpoint lookup failed")
	var failLookup bool
	var lookups int
	session.SetRoundCheckpoints(func(_ context.Context, jobID string) (workerrecords.Round, bool, error) {
		lookups++
		if failLookup {
			return workerrecords.Round{}, false, readErr
		}
		if jobID == "job-a" {
			return workerrecords.Round{JobID: jobID, CheckpointID: "chk-round-a", SettledAt: "2026-01-01T00:00:00Z"}, true, nil
		}
		return workerrecords.Round{}, false, nil
	})
	t.Cleanup(func() { session.SetRoundCheckpoints(nil) })

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	taskA := &api.WorkerTask{ID: "job-a", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkerFolders: folders, Scope: &scope}

	// Opening job-a with lost checkpoint A sets the unreadable mark and asks once.
	lookups = 0
	var unreadableErr *session.ResultUnreadableError
	if _, manifest, _, err := session.OpenTaskCheckpointStore(t.Context(), taskA, ""); !errors.As(err, &unreadableErr) || !errors.Is(err, checkpoint.ErrCheckpointNotFound) {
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
	if _, manifest, _, err := session.OpenTaskCheckpointStore(t.Context(), taskA, ""); !errors.Is(err, readErr) || manifest.CheckpointID != "" {
		t.Fatalf("failed lookup opened %q with err=%v, want empty manifest and %v", manifest.CheckpointID, err, readErr)
	}
	if lookups != 1 {
		t.Fatalf("failed lookup performed %d round lookups, want 1", lookups)
	}
	if !session.ResultUnreadable(taskA.ID) {
		t.Fatal("failed round lookup cleared ResultUnreadable(job-a), want mark preserved")
	}

	// A failed lookup on a job without the mark neither sets it nor opens B.
	fresh := &api.WorkerTask{ID: "job-fresh-lookup-fail", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkerFolders: folders, Scope: &scope}
	lookups = 0
	if _, manifest, _, err := session.OpenTaskCheckpointStore(t.Context(), fresh, ""); !errors.Is(err, readErr) || manifest.CheckpointID != "" {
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

func TestApplyTaskCheckpointWritesParentAfterChildReceipt(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name      string
		dropFileB bool
	}{
		{name: "child_dropped_parent_file", dropFileB: true},
		{name: "parent_change_taken_back_after_child_landed", dropFileB: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary, overlay, recoveryRoot := t.TempDir(), t.TempDir(), t.TempDir()
			testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(primary, "a.txt"), []byte("base-a\n"), 0o644))
			testutil.FailErr(t, "seed b.txt", os.WriteFile(filepath.Join(primary, "b.txt"), []byte("base-b\n"), 0o644))
			roots := checkpointRoots(primary)
			folders := testbaseline.Folders(t, overlay)
			store, err := checkpoint.NewStore(filepath.Join(recoveryRoot, "checkpoints"))
			testutil.FailErr(t, "open checkpoint store", err)
			coord, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
				RootDir:         filepath.Join(recoveryRoot, "state"),
				CheckpointStore: store,
			})
			testutil.FailErr(t, "open recovery coordinator", err)

			rootSpec := layeredfs.RootSpec{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}
			publish := func(id string, parents []string, work func(*layeredfs.Core) error) {
				core, err := layeredfs.New(layeredfs.Config{
					ViewID: "view-" + id, BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{rootSpec},
				})
				testutil.FailErr(t, "create core "+id, err)
				defer func() { _ = core.ReleaseView() }()
				testutil.FailErr(t, "work "+id, work(core))
				pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
					WorkerID: "job-" + id, TaskID: "job-" + id, ProjectID: testdbseed.DefaultProjectID,
					SourceGeneration: "gen-" + id, Core: core, Store: store,
					SelectedRoots: []layeredfs.RootSpec{rootSpec}, ParentCheckpoints: parents,
				})
				testutil.FailErr(t, "create publisher "+id, err)
				_, err = pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: id, Trigger: checkpoint.TriggerWorkerCompletion})
				testutil.FailErr(t, "publish "+id, err)
			}

			publish("cp-parent", nil, func(core *layeredfs.Core) error {
				if _, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "a.txt"}, []byte("parent-a\n"), 0o644); err != nil {
					return err
				}
				_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"}, []byte("parent-b\n"), 0o644)
				return err
			})
			publish("cp-child", []string{"cp-parent"}, func(core *layeredfs.Core) error {
				_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "c.txt"}, []byte("child-c\n"), 0o644)
				return err
			})

			promoter, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{
				Store: store, TargetRoots: map[string]string{"primary": primary}, PrimaryRoot: "primary",
			})
			testutil.FailErr(t, "new promoter", err)
			var resolutions map[layeredfs.QualifiedPath]checkpoint.ConflictResolution
			if tc.dropFileB {
				bPath := layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"}
				resolutions = map[layeredfs.QualifiedPath]checkpoint.ConflictResolution{
					bPath: {Path: bPath, Choice: checkpoint.ResolutionKeepTarget},
				}
			}
			childTxn, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx-child"), ID: "child-land"})
			testutil.FailErr(t, "begin child txn", err)
			_, err = coord.PromoteStackedCheckpoint(ctx, recovery.StackedPromotionRequest{
				ChildCheckpointID: "cp-child",
				TargetRoots:       map[string]string{"primary": primary},
				Promoter:          promoter,
				Transaction:       childTxn,
				Resolutions:       resolutions,
			})
			testutil.FailErr(t, "promote stacked child", err)
			testutil.FailErr(t, "commit child txn", childTxn.Commit())
			testutil.FailErr(t, "settle stacked child", coord.SettleStackedPromotion("cp-child"))

			// Verify child landing receipt and trunk files BEFORE any later edits.
			childReceipt, hasChildReceipt, err := coord.LoadLandingReceipt("cp-child")
			testutil.FailErr(t, "load child landing receipt before later edits", err)
			if !hasChildReceipt || childReceipt.CheckpointID != "cp-child" {
				t.Fatalf("child landing receipt before later edits = (%+v, ok=%v), want cp-child", childReceipt, hasChildReceipt)
			}
			for rel, want := range map[string]string{
				"a.txt": "parent-a\n",
				"b.txt": func() string {
					if tc.dropFileB {
						return "base-b\n"
					}
					return "parent-b\n"
				}(),
				"c.txt": "child-c\n",
			} {
				got, err := os.ReadFile(filepath.Join(primary, rel))
				testutil.FailErr(t, "read "+rel+" before later edits", err)
				if string(got) != want {
					t.Fatalf("%s before later edits = %q, want %q", rel, got, want)
				}
			}

			if !tc.dropFileB {
				testutil.FailErr(t, "revert a.txt", os.WriteFile(filepath.Join(primary, "a.txt"), []byte("base-a\n"), 0o644))
				testutil.FailErr(t, "revert b.txt", os.WriteFile(filepath.Join(primary, "b.txt"), []byte("base-b\n"), 0o644))
			}

			meta := workspace.JobMeta{
				SnapshotComplete:          true,
				LastPublishedCheckpointID: "cp-parent",
				CheckpointStoreDir:        store.RootDir(),
				Roots:                     []workspace.JobMetaRoot{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}},
			}
			testutil.FailErr(t, "write parent job meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(filepath.Clean(folders.WorkspaceRoot)), meta))
			parentTask := &api.WorkerTask{
				ID: "job-cp-parent", ProjectID: testdbseed.DefaultProjectID,
				WorkspaceRootID: "primary", WorkspacePath: primary, WorkerFolders: folders,
			}

			_, manifest, parentPromoter, ok, err := session.NewTaskCheckpointPromoter(ctx, parentTask, roots, "cp-parent")
			testutil.FailErr(t, "new parent promoter", err)
			if !ok {
				t.Fatal("expected parent checkpoint promoter")
			}
			preview, err := parentPromoter.Preview(ctx, checkpoint.PreviewRequest{
				CheckpointID: manifest.CheckpointID, ExpectedWorkerID: manifest.WorkerID, ExpectedProjectID: parentTask.ProjectID,
			})
			testutil.FailErr(t, "preview parent checkpoint", err)

			parentTxn, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx-parent"), ID: "parent-land"})
			testutil.FailErr(t, "begin parent txn", err)
			testutil.FailErr(t, "apply parent checkpoint", session.ApplyTaskCheckpoint(ctx, parentTxn, parentTask, roots, preview))
			testutil.FailErr(t, "commit parent txn", parentTxn.Commit())

			gotB, err := os.ReadFile(filepath.Join(primary, "b.txt"))
			testutil.FailErr(t, "read b.txt", err)
			if string(gotB) != "parent-b\n" {
				t.Fatalf("b.txt = %q, want %q", gotB, "parent-b\n")
			}
			gotA, err := os.ReadFile(filepath.Join(primary, "a.txt"))
			testutil.FailErr(t, "read a.txt", err)
			if string(gotA) != "parent-a\n" {
				t.Fatalf("a.txt = %q, want %q", gotA, "parent-a\n")
			}
			gotC, err := os.ReadFile(filepath.Join(primary, "c.txt"))
			testutil.FailErr(t, "read c.txt", err)
			if string(gotC) != "child-c\n" {
				t.Fatalf("c.txt = %q, want %q", gotC, "child-c\n")
			}
			childReceiptAfter, hasChildReceiptAfter, err := coord.LoadLandingReceipt("cp-child")
			testutil.FailErr(t, "load child landing receipt after parent apply", err)
			if !hasChildReceiptAfter || childReceiptAfter.CheckpointID != "cp-child" {
				t.Fatalf("child landing receipt after parent apply = (%+v, ok=%v), want cp-child", childReceiptAfter, hasChildReceiptAfter)
			}

			// RevalidateTaskCheckpointPreview must return ErrStalePreviewCheckpointChanged when the task has no checkpoint (!ok).
			noCPTask := &api.WorkerTask{ID: "job-no-cp", ProjectID: testdbseed.DefaultProjectID, WorkspaceRootID: "primary", WorkspacePath: primary}
			if err := session.RevalidateTaskCheckpointPreview(ctx, noCPTask, roots, preview); !errors.Is(err, checkpoint.ErrStalePreviewCheckpointChanged) {
				t.Fatalf("revalidate missing checkpoint err = %v, want ErrStalePreviewCheckpointChanged", err)
			}
		})
	}
}
