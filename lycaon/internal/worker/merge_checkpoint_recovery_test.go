package worker

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEmptyCheckpointPromotionRollsBackRefsOnCommitFailure(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "store.db")
	store := NewSQLStore(sqlDB)
	queueServices := NewSQLServices(sqlDB, 8)
	queue := queueServices.Queue
	primary := t.TempDir()
	testdbseed.InsertSessionWithRoot(t, sqlDB, "parent", testdbseed.DefaultProjectID, primary)
	id, err := queue.Enqueue(ctx, api.WorkerTask{ID: "refs-only", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, AgentType: "implementer", Prompt: "checkpoint", Brief: "retain refs", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}})
	testutil.FailErr(t, "enqueue worker", err)

	overlay := filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches", id)
	baseline := testbaseline.Durable(t, "root", sqlDB, id, primary)
	cpStore := openRecoveryCheckpointStore(t)
	core, err := layeredfs.New(layeredfs.Config{ViewID: "refs-only", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}}})
	testutil.FailErr(t, "worker view", err)
	defer func() { _ = core.ReleaseView() }()
	testutil.FailErr(t, "target object directory", os.MkdirAll(filepath.Join(primary, ".git/objects"), 0755))
	oid, err := gittest.WriteLooseObject(checkpoint.CheckpointGitObjectsDir(cpStore.RootDir(), "refs-only", ""), "blob", []byte("retained object"))
	testutil.FailErr(t, "checkpoint object", err)
	publisher, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{Core: core, Store: cpStore, WorkerID: id, TaskID: id, ProjectID: testdbseed.DefaultProjectID})
	testutil.FailErr(t, "publisher", err)
	_, err = publisher.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "refs-only", Trigger: checkpoint.TriggerWorkerCompletion, PrivateGit: checkpoint.PrivateGitSnapshot{Refs: map[string]string{"refs/heads/feature": oid}}})
	testutil.FailErr(t, "publish refs checkpoint", err)
	bindRecoveryCheckpoint(t, overlay, primary, cpStore, "refs-only")
	_, err = store.SetWorkerWorkspace(ctx, id, overlay, baseline)
	testutil.FailErr(t, "bind worker", err)
	_, err = sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete' WHERE id = ?`, id)
	testutil.FailErr(t, "mark complete", err)
	testdbseed.SetWorkerMergeStatus(t, sqlDB, id, api.WorkerMergeStatusPending)
	svc := &MergeService{Queue: queue.reads, Branches: queue.Branches, Store: queueServices.Promotions, DataDir: t.TempDir()}
	_, err = sqlDB.ExecContext(ctx, `CREATE TRIGGER reject_refs_completion BEFORE UPDATE OF merge_status ON worker_jobs WHEN NEW.merge_status='merged' BEGIN SELECT RAISE(ABORT,'reject refs completion'); END`)
	testutil.FailErr(t, "completion fault", err)
	if _, err = svc.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{}); err == nil {
		t.Fatal("refs-only promotion ignored SQL failure")
	}
	for _, ref := range []string{"refs/lycaon/workers/refs-only/heads/feature", "refs/lycaon/checkpoints/refs-only/heads/feature"} {
		if _, err := os.Lstat(filepath.Join(primary, ".git", ref)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("refs-only rollback retained %s: %v", ref, err)
		}
	}
	if task, ok := queue.reads.Get(id); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("refs-only rollback status=%+v", task)
	}
	_, err = sqlDB.ExecContext(ctx, `DROP TRIGGER reject_refs_completion`)
	testutil.FailErr(t, "remove completion fault", err)
	result, err := svc.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{})
	testutil.FailErr(t, "retry refs-only promotion", err)
	if result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("refs-only retry status=%s", result.Status)
	}
}

// bindRecoveryCheckpoint names a published checkpoint as a branch's result, as completion does.
func bindRecoveryCheckpoint(t *testing.T, branch, source string, store *checkpoint.Store, checkpointID string) {
	t.Helper()
	meta := workspace.JobMeta{Roots: []workspace.JobMetaRoot{{ID: "primary", Label: "primary", Path: source, IsPrimary: true}}, SnapshotComplete: true}
	meta.LastPublishedCheckpointID, meta.CheckpointStoreDir = checkpointID, store.RootDir()
	testutil.FailErr(t, "record branch checkpoint", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(filepath.Clean(branch)), meta))
}

func openRecoveryCheckpointStore(t *testing.T) *checkpoint.Store {
	t.Helper()
	store, err := checkpoint.NewStore(filepath.Join(enginepaths.WorkerRecoveryRootUnder(t.TempDir()), "checkpoints"))
	testutil.FailErr(t, "open recovery checkpoint store", err)
	return store
}

func TestCheckpointPromotionSingleStageCleanAndStage1Resolutions(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "store.db")
	store := NewSQLStore(sqlDB)
	queueServices := NewSQLServices(sqlDB, 8)
	queue := queueServices.Queue
	primary := t.TempDir()
	secondary := t.TempDir()
	testdbseed.InsertSessionWithRoot(t, sqlDB, "parent-dedup", testdbseed.DefaultProjectID, primary)

	testutil.FailErr(t, "seed app.go", os.WriteFile(filepath.Join(primary, "app.go"), []byte("package app\n\nfunc A() int { return 1 }\n\nfunc B() int { return 2 }\n"), 0o644))
	testutil.FailErr(t, "seed obsolete.txt", os.WriteFile(filepath.Join(primary, "obsolete.txt"), []byte("delete-me\n"), 0o644))
	testutil.FailErr(t, "seed exec.sh", os.WriteFile(filepath.Join(primary, "exec.sh"), []byte("#!/bin/sh\necho hi\n"), 0o644))
	testutil.FailErr(t, "seed replaced dir", os.MkdirAll(filepath.Join(primary, "replaced"), 0o755))
	testutil.FailErr(t, "seed replaced/child.txt", os.WriteFile(filepath.Join(primary, "replaced", "child.txt"), []byte("child\n"), 0o644))
	testutil.FailErr(t, "seed conflict.txt", os.WriteFile(filepath.Join(primary, "conflict.txt"), []byte("base-v1\n"), 0o644))

	jobID, err := queue.Enqueue(ctx, api.WorkerTask{
		ID: "job-cp-dedup", ParentSessionID: "parent-dedup", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, AgentType: "implementer", Prompt: "dedup", Brief: "dedup stage1/stage2",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
	})
	testutil.FailErr(t, "enqueue worker", err)

	overlay := filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches", jobID)
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlay, 0o755))
	baseline := testbaseline.Durable(t, "root", sqlDB, jobID, primary)
	cpStore := openRecoveryCheckpointStore(t)

	core, err := layeredfs.New(layeredfs.Config{
		ViewID: "view-dedup", BackingDir: t.TempDir(),
		Roots: []layeredfs.RootSpec{
			{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true},
			{ID: "docs", Label: "docs", TrunkPath: secondary},
		},
	})
	testutil.FailErr(t, "new core", err)
	defer func() { _ = core.ReleaseView() }()

	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}, []byte("package app\n\nfunc A() int { return 1 }\n\nfunc B() int { return 22 }\n"), 0o644)
	testutil.FailErr(t, "worker app.go", err)
	rawBin := []byte{0xff, 0xfe, 0x00, 0x01, 0x80}
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "bin.dat"}, rawBin, 0o640)
	testutil.FailErr(t, "worker bin.dat", err)
	testutil.FailErr(t, "worker remove obsolete.txt", core.Unlink(layeredfs.QualifiedPath{RootID: "primary", Rel: "obsolete.txt"}, false))
	_, err = core.SetAttr(layeredfs.QualifiedPath{RootID: "primary", Rel: "exec.sh"}, layeredfs.SetAttrRequest{Mode: new(fs.FileMode(0o755))})
	testutil.FailErr(t, "worker chmod exec.sh", err)
	testutil.FailErr(t, "worker remove replaced child", core.Unlink(layeredfs.QualifiedPath{RootID: "primary", Rel: "replaced/child.txt"}, false))
	testutil.FailErr(t, "worker remove replaced dir", core.Unlink(layeredfs.QualifiedPath{RootID: "primary", Rel: "replaced"}, true))
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "replaced"}, []byte("now-a-file\n"), 0o644)
	testutil.FailErr(t, "worker write replaced file", err)
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "conflict.txt"}, []byte("worker-v2\n"), 0o644)
	testutil.FailErr(t, "worker conflict.txt", err)
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "docs", Rel: "guide.md"}, []byte("# Guide\n"), 0o644)
	testutil.FailErr(t, "worker @docs/guide.md", err)

	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core: core, Store: cpStore, WorkerID: jobID, TaskID: jobID, ProjectID: testdbseed.DefaultProjectID,
	})
	testutil.FailErr(t, "publisher", err)
	_, err = pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "chk-dedup-1", Trigger: checkpoint.TriggerWorkerCompletion})
	testutil.FailErr(t, "publish", err)

	meta := workspace.JobMeta{
		Roots: []workspace.JobMetaRoot{
			{ID: "primary", Label: "primary", Path: primary, IsPrimary: true},
			{ID: "docs", Label: "docs", Path: secondary},
		},
		SnapshotComplete: true,
	}
	meta.LastPublishedCheckpointID, meta.CheckpointStoreDir = "chk-dedup-1", cpStore.RootDir()
	testutil.FailErr(t, "write job meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(filepath.Clean(overlay)), meta))
	_, err = store.SetWorkerWorkspace(ctx, jobID, overlay, baseline)
	testutil.FailErr(t, "bind worker", err)
	_, err = sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete' WHERE id = ?`, jobID)
	testutil.FailErr(t, "mark complete", err)
	testdbseed.SetWorkerMergeStatus(t, sqlDB, jobID, api.WorkerMergeStatusPending)

	// Advance trunk on app.go (clean 3-way merge) and conflict.txt (overlapping conflict).
	testutil.FailErr(t, "trunk app.go", os.WriteFile(filepath.Join(primary, "app.go"), []byte("package app\n\nfunc A() int { return 10 }\n\nfunc B() int { return 2 }\n"), 0o644))
	testutil.FailErr(t, "trunk conflict.txt", os.WriteFile(filepath.Join(primary, "conflict.txt"), []byte("trunk-v2\n"), 0o644))

	svc := &MergeService{Queue: queue.reads, Branches: queue.Branches, Store: queueServices.Promotions, DataDir: t.TempDir()}
	_, err = svc.PreviewForSession(ctx, "parent-dedup", jobID, "summary", nil)
	testutil.FailErr(t, "PreviewForSession", err)

	resInput := api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{{Path: "conflict.txt", Action: api.WorkerPromoteResolutionActionKeepTheirs}},
	}
	_, err = sqlDB.ExecContext(ctx, `CREATE TRIGGER reject_dedup_completion BEFORE UPDATE OF merge_status ON worker_jobs WHEN NEW.merge_status='merged' BEGIN SELECT RAISE(ABORT,'reject dedup completion'); END`)
	testutil.FailErr(t, "install trigger", err)
	if _, err := svc.PromoteOverlay(ctx, "parent-dedup", jobID, resInput); err == nil || !strings.Contains(err.Error(), "reject dedup completion") {
		t.Fatalf("PromoteOverlay with SQL trigger = %v, want reject dedup completion", err)
	}
	// Verify full rollback of both Stage-1 resolution and Stage-2 checkpoint effects.
	if got, _ := os.ReadFile(filepath.Join(primary, "conflict.txt")); string(got) != "trunk-v2\n" {
		t.Fatalf("conflict.txt after rollback = %q, want trunk-v2", got)
	}
	if _, err := os.Stat(filepath.Join(primary, "obsolete.txt")); err != nil {
		t.Fatalf("obsolete.txt missing after rollback: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(secondary, "guide.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("secondary guide.md survived rollback: %v", err)
	}

	_, err = sqlDB.ExecContext(ctx, `DROP TRIGGER reject_dedup_completion`)
	testutil.FailErr(t, "drop trigger", err)
	_, err = svc.PreviewForSession(ctx, "parent-dedup", jobID, "summary", nil)
	testutil.FailErr(t, "refresh PreviewForSession", err)
	out, err := svc.PromoteOverlay(ctx, "parent-dedup", jobID, resInput)
	testutil.FailErr(t, "PromoteOverlay retry", err)
	if out.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status = %q, want merged", out.Status)
	}
	if got, err := os.ReadFile(filepath.Join(primary, "app.go")); err != nil || string(got) != "package app\n\nfunc A() int { return 10 }\n\nfunc B() int { return 22 }\n" {
		t.Fatalf("merged app.go = %q (err=%v)", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(primary, "bin.dat")); err != nil || !bytes.Equal(got, rawBin) {
		t.Fatalf("bin.dat = %x (err=%v), want %x", got, err, rawBin)
	}
	if _, err := os.Lstat(filepath.Join(primary, "obsolete.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("obsolete.txt survived delete promotion: %v", err)
	}
	if info, err := os.Stat(filepath.Join(primary, "exec.sh")); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("exec.sh mode = %v (err=%v), want 0755", info, err)
	}
	if got, err := os.ReadFile(filepath.Join(primary, "replaced")); err != nil || string(got) != "now-a-file\n" {
		t.Fatalf("structural replaced = %q (err=%v), want now-a-file", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(primary, "conflict.txt")); err != nil || string(got) != "worker-v2\n" {
		t.Fatalf("resolved conflict.txt = %q (err=%v), want worker-v2", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(secondary, "guide.md")); err != nil || string(got) != "# Guide\n" {
		t.Fatalf("secondary guide.md = %q (err=%v)", got, err)
	}
}

type withdrawRecord struct {
	path string
	done bool
	err  error
}

// Capture runs after the merge claim and preview validation, before applying any files.
func (w *withdrawRecord) RecordPromotedPrimaryPaths(context.Context, string, []tools.PrimaryMutation) {
	w.err = os.Rename(w.path, w.path+".held")
	w.done = true
}

func TestLandingRequiresTheChosenCheckpoint(t *testing.T) {
	t.Run("single", func(t *testing.T) { checkInterruptedLanding(t, false) })
	t.Run("stacked", func(t *testing.T) { checkInterruptedLanding(t, true) })
}

func checkInterruptedLanding(t *testing.T, stacked bool) {
	ctx := t.Context()
	selector := fixtureMountedSelector()
	f := newLayeredWorkerFixture(t, selector)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Dir(f.branches))
	parent := f.claim(t)
	task := f.completeWithChange(t, parent, func() {
		writeThroughClaimedView(t, selector, parent, "main.go", "package parent\n")
	})
	if stacked {
		child := f.claimChild(t, parent.ID)
		task = f.completeWithChange(t, child, func() {
			writeThroughClaimedView(t, selector, child, "child.go", "package child\n")
		})
	}
	_, manifest, ok, err := session.OpenTaskCheckpointStore(ctx, task, "")
	testutil.FailErr(t, "open chosen checkpoint", err)
	if !ok || manifest.CheckpointID == "" || (len(manifest.ParentCheckpoints) > 0) != stacked {
		t.Fatalf("wrong choice: checkpoint %q with parents %v", manifest.CheckpointID, manifest.ParentCheckpoints)
	}
	capture := &withdrawRecord{path: filepath.Join(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot), enginepaths.WorkerRecord.Name())}
	svc := &MergeService{Queue: f.queue.reads, Branches: f.queue.Branches, Store: f.promotions, Lanes: &WorkerLanes{Records: workerrecords.New(f.db)}, DataDir: t.TempDir(), Workspace: f.manager, Captures: capture}
	result, err := svc.PromoteOverlay(ctx, "", task.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "withdraw the selected record", capture.err)
	if !capture.done || !errors.Is(err, checkpoint.ErrStalePreviewCheckpointChanged) || result.Status == api.WorkerMergeStatusMerged {
		t.Fatalf("withdrawn=%v, merge status=%s, failure=%v", capture.done, result.Status, err)
	}
	tx, err := beginPromoteTransaction(t.TempDir(), task.ID, nil)
	testutil.FailErr(t, "begin separate application", err)
	if err := session.ApplyTaskCheckpoint(ctx, tx.txn, task, svc.taskRootRefs(ctx, task), &checkpoint.PromotionPreview{CheckpointID: manifest.CheckpointID}); !errors.Is(err, checkpoint.ErrStalePreviewCheckpointChanged) {
		t.Fatalf("applying a missing selection returned %v", err)
	}
	testutil.FailErr(t, "close separate application", tx.txn.Rollback(ctx))
	if got, ok := f.queue.reads.Get(task.ID); !ok || got.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("withdrawn record left job %+v", got)
	}
	assertFileHolds(t, filepath.Join(f.source, "main.go"), "package main\n")
	if _, err := os.Lstat(filepath.Join(f.source, "child.go")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child path after failed landing: %v", err)
	}
	testutil.FailErr(t, "restore record", os.Rename(capture.path+".held", capture.path))
	svc.Captures = nil
	result, err = svc.PromoteOverlay(ctx, "", task.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "land the restored checkpoint", err)
	if got, ok := f.queue.reads.Get(task.ID); !ok || got.MergeStatus != api.WorkerMergeStatusMerged || result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("restored record left job %+v, result %s", got, result.Status)
	}
	assertFileHolds(t, filepath.Join(f.source, "main.go"), "package parent\n")
	if stacked {
		assertFileHolds(t, filepath.Join(f.source, "child.go"), "package child\n")
	}
}

func TestOnePreviewPerLandingRefusesMidLandingProjectEdits(t *testing.T) {
	for _, stacked := range []bool{false, true} {
		for _, mode := range []string{"mergeable", "breaks_syntax"} {
			name := "plain/" + mode
			if stacked {
				name = "stacked/" + mode
			}
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				selector := fixtureMountedSelector()
				f := layeredWorkerAt(t, selector, t.TempDir(), workspace.Filesystem{})
				base := "package main\nvar a = 1\n// first\n// middle\n// last\nvar b = 2\n"
				testutil.FailErr(t, "seed main", os.WriteFile(filepath.Join(f.source, "main.go"), []byte(base), 0o644))

				var task *api.WorkerTask
				workerText := strings.Replace(base, "a = 1", "a = 3", 1)
				if mode == "breaks_syntax" {
					workerText = strings.Replace(base, "var a", "/* var a", 1) + "*/\n"
				}
				if !stacked {
					task = f.claim(t)
					task = f.completeWithChange(t, task, func() {
						writeThroughClaimedView(t, selector, task, "main.go", workerText)
					})
				} else {
					parent := f.claim(t)
					parent = f.completeWithChange(t, parent, func() {
						writeThroughClaimedView(t, selector, parent, "parent.go", "package main\nvar p = 1\n")
					})
					child := f.claimChild(t, parent.ID)
					task = f.completeWithChange(t, child, func() {
						writeThroughClaimedView(t, selector, child, "main.go", workerText)
					})
				}

				laterProject := strings.Replace(base, "b = 2", "b = 4", 1)
				if mode == "breaks_syntax" {
					laterProject = strings.Replace(base, "middle", "*/ broken", 1)
				}
				edited := false
				svc := newMergeServiceForFixture(t, f)
				svc.Captures = promoteCaptureHook(func() {
					if edited {
						return
					}
					edited = true
					testutil.FailErr(t, "edit project between check and write", os.WriteFile(filepath.Join(f.source, "main.go"), []byte(laterProject), 0o644))
				})

				_, err := svc.PromoteOverlay(ctx, "", task.ID, api.PromoteOverlayInput{})
				if !errors.Is(err, checkpoint.ErrStalePreviewTargetChanged) {
					t.Fatalf("first attempt err = %v, want ErrStalePreviewTargetChanged", err)
				}
				// Nothing written; project keeps its edit and task stays pending.
				assertFileHolds(t, filepath.Join(f.source, "main.go"), laterProject)
				gotTask, ok := f.queue.reads.Get(task.ID)
				if !ok || gotTask.MergeStatus != api.WorkerMergeStatusPending {
					t.Fatalf("task status = %v (ok=%v), want pending", gotTask, ok)
				}

				// Next attempt without mid-landing mutation sees the new project content.
				svc.Captures = nil
				res, err := svc.PromoteOverlay(ctx, "", task.ID, api.PromoteOverlayInput{})
				if mode == "breaks_syntax" {
					overlayRequireRejectCode(t, err, policycode.OverlayPromoteSyntaxUnhealthy.String())
					assertFileHolds(t, filepath.Join(f.source, "main.go"), laterProject)
					return
				}
				testutil.FailErr(t, "second attempt lands both", err)
				if res.Status != api.WorkerMergeStatusMerged {
					t.Fatalf("status = %v, want merged", res.Status)
				}
				want := strings.Replace(workerText, "b = 2", "b = 4", 1)
				assertFileHolds(t, filepath.Join(f.source, "main.go"), want)
				if stacked {
					assertFileHolds(t, filepath.Join(f.source, "parent.go"), "package main\nvar p = 1\n")
				}
			})
		}
	}
}

func TestRevalidateTaskCheckpointPreviewRejectsNil(t *testing.T) {
	if err := session.RevalidateTaskCheckpointPreview(t.Context(), &api.WorkerTask{ID: "empty"}, nil, nil); !errors.Is(err, checkpoint.ErrStalePreviewCheckpointChanged) {
		t.Fatalf("nil preview err = %v, want ErrStalePreviewCheckpointChanged", err)
	}
}

func TestStackedReviewShownThenLandedAndParentEditInvalidates(t *testing.T) {
	ctx := t.Context()
	selector := fixtureMountedSelector()
	f := layeredWorkerAt(t, selector, t.TempDir(), workspace.Filesystem{})
	testutil.FailErr(t, "seed parent file", os.WriteFile(filepath.Join(f.source, "parent.go"), []byte("package main\nvar p = 1\n"), 0o644))
	testutil.FailErr(t, "seed child file", os.WriteFile(filepath.Join(f.source, "child.go"), []byte("package main\nvar c = 1\n"), 0o644))

	parent := f.claim(t)
	parent = f.completeWithChange(t, parent, func() {
		writeThroughClaimedView(t, selector, parent, "parent.go", "package main\nvar p = 2\n")
	})
	child := f.claimChild(t, parent.ID)
	child = f.completeWithChange(t, child, func() {
		writeThroughClaimedView(t, selector, child, "child.go", "package main\nvar c = 2\n")
	})
	svc := newMergeServiceForFixture(t, f)
	parentRes, err := svc.PromoteOverlay(ctx, "", parent.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "land parent", err)
	if parentRes.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("parent status = %v", parentRes.Status)
	}
	// Conflict on child.go so a stacked review is stored with BranchCheckpointID != CheckpointID.
	testutil.FailErr(t, "edit child.go in project", os.WriteFile(filepath.Join(f.source, "child.go"), []byte("package main\nvar c = 9\n"), 0o644))
	_, err = svc.PromoteOverlay(ctx, "", child.ID, api.PromoteOverlayInput{})
	overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())

	// 617 D: Editing the landed parent's file between review and landing invalidates the stored review.
	testutil.FailErr(t, "edit parent.go after review", os.WriteFile(filepath.Join(f.source, "parent.go"), []byte("package main\nvar p = 99\n"), 0o644))
	_, err = svc.PromoteOverlay(ctx, "", child.ID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{{Path: "child.go", Action: api.WorkerPromoteResolutionActionKeepTheirs}},
	})
	if !errors.Is(err, checkpoint.ErrStalePreviewTargetChanged) {
		t.Fatalf("parent edit between review and landing err = %v, want ErrStalePreviewTargetChanged", err)
	}

	// Restore parent.go and clear stale review, show review anew, then land with resolution (617 E).
	svc.reviews.replace(child.ID, nil, nil)
	_, err = svc.PromoteOverlay(ctx, "", child.ID, api.PromoteOverlayInput{})
	overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
	res, err := svc.PromoteOverlay(ctx, "", child.ID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{{Path: "child.go", Action: api.WorkerPromoteResolutionActionKeepTheirs}},
	})
	testutil.FailErr(t, "land stacked result after stored review", err)
	if res.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status = %v, want merged", res.Status)
	}
	assertFileHolds(t, filepath.Join(f.source, "child.go"), "package main\nvar c = 2\n")
	assertFileHolds(t, filepath.Join(f.source, "parent.go"), "package main\nvar p = 99\n")
}

func TestEmptyCheckpointPromoteReusesBoundPreview(t *testing.T) {
	for _, stacked := range []bool{false, true} {
		name := "plain"
		if stacked {
			name = "stacked"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			selector := fixtureMountedSelector()
			f := layeredWorkerAt(t, selector, t.TempDir(), workspace.Filesystem{})
			testutil.FailErr(t, "seed parent file", os.WriteFile(filepath.Join(f.source, "parent.go"), []byte("package main\nvar p = 1\n"), 0o644))
			testutil.FailErr(t, "seed child file", os.WriteFile(filepath.Join(f.source, "child.go"), []byte("package main\nvar c = 1\n"), 0o644))
			svc := newMergeServiceForFixture(t, f)

			var task *api.WorkerTask
			if stacked {
				parent := f.claim(t)
				parent = f.completeWithChange(t, parent, func() {
					writeThroughClaimedView(t, selector, parent, "parent.go", "package main\nvar p = 2\n")
				})
				parentRes, err := svc.PromoteOverlay(ctx, "", parent.ID, api.PromoteOverlayInput{})
				testutil.FailErr(t, "land parent", err)
				if parentRes.Status != api.WorkerMergeStatusMerged {
					t.Fatalf("parent status = %v", parentRes.Status)
				}
				task = f.claimChild(t, parent.ID)
			} else {
				task = f.claim(t)
			}
			const converged = "package main\nvar c = 2\n"
			task = f.completeWithChange(t, task, func() {
				writeThroughClaimedView(t, selector, task, "child.go", converged)
			})
			// Converge the project file to the exact worker bytes so PromoteOverlay takes finalizeEmptyPromote.
			testutil.FailErr(t, "converge child file", os.WriteFile(filepath.Join(f.source, "child.go"), []byte(converged), 0o644))

			res, err := svc.PromoteOverlay(ctx, "", task.ID, api.PromoteOverlayInput{})
			testutil.FailErr(t, "promote empty checkpoint", err)
			if res.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("status = %v, want merged", res.Status)
			}
			wantParent := "package main\nvar p = 1\n"
			if stacked {
				wantParent = "package main\nvar p = 2\n"
			}
			assertFileHolds(t, filepath.Join(f.source, "parent.go"), wantParent)
			assertFileHolds(t, filepath.Join(f.source, "child.go"), converged)
		})
	}
}

func TestFailedCheckpointListingKeepsTheResult(t *testing.T) {
	for _, when := range []string{"plan", "finish", "empty"} {
		t.Run(when, func(t *testing.T) {
			seed := func(t *testing.T, file string) { writeProject(t, file, "base\n") }
			edit := workerWrites("worker\n")
			if when == "empty" {
				edit = func(*testing.T, *layeredfs.Core) {}
			}
			result := newSharedFileResult(t, seed, edit, func(*testing.T, string) {})
			task, ok := result.tasks.Get(result.jobID)
			if !ok {
				t.Fatal("pending checkpoint missing")
			}
			meta := enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot)
			broken := false
			fail := func() {
				if broken {
					t.Fatal("plan continued with inaccessible topology")
				}
				if when == "finish" {
					got, err := os.ReadFile(result.file)
					testutil.FailErr(t, "read applied file", err)
					if string(got) != "worker\n" {
						t.Fatalf("expected change before final listing, got %q", got)
					}
				}
				testutil.FailErr(t, "move checkpoint record", os.Rename(meta, meta+".held"))
				broken = true
			}
			if when == "plan" {
				fail()
			} else {
				result.service.beforeSettle = func(context.Context) { fail() }
			}
			out, err := result.service.PromoteOverlay(t.Context(), "parent", result.jobID, api.PromoteOverlayInput{})
			if !broken || err == nil || out.Status == api.WorkerMergeStatusMerged || out.OverlayPromotion != nil {
				t.Fatalf("broken %v, promotion %s, error %v", broken, out.Status, err)
			}
			testutil.FailErr(t, "restore checkpoint record", os.Rename(meta+".held", meta))
			got, err := os.ReadFile(result.file)
			testutil.FailErr(t, "read project after failed listing", err)
			if string(got) != "base\n" {
				t.Fatalf("project left changed: %q", got)
			}
			pending, ok := result.tasks.Get(result.jobID)
			if !ok || pending.MergeStatus != api.WorkerMergeStatusPending || pending.WorkspaceRoot != task.WorkspaceRoot {
				t.Fatalf("pending checkpoint lost: %+v", pending)
			}
			if _, err := os.Stat(task.WorkspaceRoot); err != nil {
				t.Fatalf("worker folder unavailable: %v", err)
			}
		})
	}
}

func TestCheckpointDistinguishesLiteralAndQualifiedPaths(t *testing.T) {
	for _, action := range []api.WorkerPromoteResolutionAction{api.WorkerPromoteResolutionActionKeepTheirs, api.WorkerPromoteResolutionActionDrop} {
		t.Run(string(action), func(t *testing.T) {
			ctx := t.Context()
			const literal, qualified = "./@library/file.txt", "@library/file.txt"
			f := overlayNewSQLFixture(t, map[string][]byte{qualified: []byte("base\n")})
			library := t.TempDir()
			primaryFile, libraryFile := filepath.Join(f.primary, qualified), filepath.Join(library, "file.txt")
			testutil.FailErr(t, "seed library", os.WriteFile(libraryFile, []byte("base\n"), 0644))
			id, err := f.svcs.Queue.Enqueue(ctx, api.WorkerTask{ID: "literal", ParentSessionID: f.parent, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.primary, AgentType: "implementer", Prompt: "edit", Brief: "edit", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}})
			testutil.FailErr(t, "enqueue", err)
			branch := filepath.Join(f.dataDir, "worker-branches", id)
			testutil.FailErr(t, "make branch", os.MkdirAll(branch, 0755))
			baseline := testbaseline.Durable(t, "primary", f.sqlDB, id, f.primary)
			store := openRecoveryCheckpointStore(t)
			core, err := layeredfs.New(layeredfs.Config{ViewID: "view", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{
				{ID: "primary", Label: "primary", TrunkPath: f.primary, IsPrimary: true}, {ID: "library", Label: "library", TrunkPath: library}}})
			testutil.FailErr(t, "open layered worker", err)
			defer func() { _ = core.ReleaseView() }()
			_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: qualified}, []byte("worker\n"), 0644)
			testutil.FailErr(t, "edit literal", err)
			_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "library", Rel: "file.txt"}, []byte("library\n"), 0644)
			testutil.FailErr(t, "edit library", err)
			pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{Core: core, Store: store, WorkerID: id, TaskID: id, ProjectID: testdbseed.DefaultProjectID})
			testutil.FailErr(t, "make publisher", err)
			_, err = pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "paired", Trigger: checkpoint.TriggerWorkerCompletion})
			testutil.FailErr(t, "publish", err)
			meta := workspace.JobMeta{Roots: []workspace.JobMetaRoot{{ID: "primary", Label: "primary", Path: f.primary, IsPrimary: true}, {ID: "library", Label: "library", Path: library}}, SnapshotComplete: true, JobMetaLineage: workspace.JobMetaLineage{LastPublishedCheckpointID: "paired", CheckpointStoreDir: store.RootDir()}}
			testutil.FailErr(t, "record checkpoint", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), meta))
			_, err = f.svcs.Queue.store.SetWorkerWorkspace(ctx, id, branch, baseline)
			testutil.FailErr(t, "bind worker", err)
			_, err = f.sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete' WHERE id = ?`, id)
			testutil.FailErr(t, "mark complete", err)
			testdbseed.SetWorkerMergeStatus(t, f.sqlDB, id, api.WorkerMergeStatusPending)
			testutil.FailErr(t, "diverge primary", os.WriteFile(primaryFile, []byte("trunk\n"), 0644))
			if _, err := f.merge.PreviewForSession(ctx, f.parent, id, "summary", []string{qualified + " "}); err == nil {
				t.Fatal("selected another file after removing part of its name")
			}
			for _, selection := range [][]string{{literal}, {qualified}, {literal, qualified}, {"./@library"}, {"@library"}, nil} {
				out, err := f.merge.PreviewForSession(ctx, f.parent, id, "summary", selection)
				testutil.FailErr(t, "preview", err)
				wantLiteral, wantLibrary := selection == nil || slices.Contains(selection, literal) || slices.Contains(selection, "./@library"), selection == nil || slices.Contains(selection, qualified) || slices.Contains(selection, "@library")
				if slices.Contains(out.Paths, literal) != wantLiteral || slices.Contains(out.Paths, qualified) != wantLibrary ||
					slices.Contains(out.CleanPaths, qualified) != wantLibrary || slices.Contains(out.CleanPaths, literal) ||
					(wantLiteral && (len(out.Conflicts) != 1 || out.Conflicts[0].Path != literal)) || (!wantLiteral && len(out.Conflicts) != 0) {
					t.Errorf("selection %q reported paths %q clean %q conflicts %+v", selection, out.Paths, out.CleanPaths, out.Conflicts)
				}
			}
			assertFile := func(file, want string) {
				got, err := os.ReadFile(file)
				testutil.FailErr(t, "read project", err)
				if string(got) != want {
					t.Fatalf("%s content %q, want %q", file, got, want)
				}
			}
			if _, err := f.merge.PromoteOverlay(ctx, f.parent, id, api.PromoteOverlayInput{}); err == nil {
				t.Fatal("accepted unresolved primary conflict")
			}
			assertFile(primaryFile, "trunk\n")
			assertFile(libraryFile, "base\n")
			out, err := f.merge.PromoteOverlay(ctx, f.parent, id, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{{Path: literal, Action: action}}})
			testutil.FailErr(t, "resolve literal", err)
			if out.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("status %s", out.Status)
			}
			if action == api.WorkerPromoteResolutionActionDrop {
				assertFile(primaryFile, "trunk\n")
			} else {
				assertFile(primaryFile, "worker\n")
			}
			assertFile(libraryFile, "library\n")
		})
	}
}

func TestKeepTheirsChecksTheSourceItLands(t *testing.T) {
	const original = "package app\n"
	const valid = "package app\nfunc Ready() {}\n"
	const broken = "package app\nfunc Ready( {\n"
	for _, source := range []string{"live", "sealed"} {
		cases := []string{"valid", "broken"}
		if source == "sealed" {
			cases = append(cases, "superseded")
		}
		for _, syntax := range cases {
			t.Run(source+"/"+syntax, func(t *testing.T) {
				ctx := t.Context()
				content, other := valid, broken
				if syntax == "broken" {
					content, other = broken, valid
				}
				const path = "app.go"
				const id = "claimed"
				f := overlayNewSQLFixture(t, map[string][]byte{path: []byte(original)})
				if source == "live" {
					f.seedPendingWorker(t, id, []string{path}, map[string][]byte{path: []byte(content)}, nil)
				} else {
					_, err := f.svcs.Queue.Enqueue(ctx, api.WorkerTask{ID: id, ParentSessionID: f.parent, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.primary, AgentType: "implementer", Prompt: "edit", Brief: "edit", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}})
					testutil.FailErr(t, "enqueue", err)
					branch := filepath.Join(f.dataDir, "worker-branches", id)
					testutil.FailErr(t, "make branch", os.MkdirAll(branch, 0755))
					baseline := testbaseline.Durable(t, "primary", f.sqlDB, id, f.primary)
					store := openRecoveryCheckpointStore(t)
					core, err := layeredfs.New(layeredfs.Config{ViewID: "view", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: f.primary, IsPrimary: true}}})
					testutil.FailErr(t, "open worker", err)
					defer func() { _ = core.ReleaseView() }()
					_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: path}, []byte(content), 0644)
					testutil.FailErr(t, "edit source", err)
					pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{Core: core, Store: store, WorkerID: id, TaskID: id, ProjectID: testdbseed.DefaultProjectID})
					testutil.FailErr(t, "publisher", err)
					_, err = pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "sealed", Trigger: checkpoint.TriggerWorkerCompletion})
					testutil.FailErr(t, "publish", err)
					bindRecoveryCheckpoint(t, branch, f.primary, store, "sealed")
					_, err = f.svcs.Queue.store.SetWorkerWorkspace(ctx, id, branch, baseline)
					testutil.FailErr(t, "bind worker", err)
					_, err = f.sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete' WHERE id = ?`, id)
					testutil.FailErr(t, "mark complete", err)
					testdbseed.SetWorkerMergeStatus(t, f.sqlDB, id, api.WorkerMergeStatusPending)
					if syntax == "superseded" {
						_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: path}, []byte("package app\nfunc Later() {}\n"), 0644)
						testutil.FailErr(t, "later work", err)
						_, err = pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "new-result", Trigger: checkpoint.TriggerWorkerCompletion})
						testutil.FailErr(t, "publish later result", err)
						f.merge.beforeSettle = func(context.Context) { bindRecoveryCheckpoint(t, branch, f.primary, store, "new-result") }
					}
					testutil.FailErr(t, "change live file", os.WriteFile(filepath.Join(branch, path), []byte(other), 0644))
				}
				out, err := f.merge.PromoteOverlay(ctx, f.parent, id, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{{Path: path, Action: api.WorkerPromoteResolutionActionKeepTheirs}}})
				want := valid
				switch syntax {
				case "superseded":
					want = original
					if !errors.Is(err, checkpoint.ErrStalePreviewCheckpointChanged) {
						t.Fatalf("superseded result returned %v, status %s", err, out.Status)
					}
				case "broken":
					want = original
					if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.OverlayPromoteSyntaxUnhealthy {
						t.Fatalf("invalid source returned %v, status %s", err, out.Status)
					}
				default:
					testutil.FailErr(t, "land valid source", err)
				}
				got, err := os.ReadFile(filepath.Join(f.primary, path))
				testutil.FailErr(t, "read landed file", err)
				if string(got) != want {
					t.Fatalf("landed %q, want %q", got, want)
				}
			})
		}
	}
}
