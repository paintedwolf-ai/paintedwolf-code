package worker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSettlementWithoutDisposalEvidence(t *testing.T) {
	for _, end := range []api.WorkerStatus{api.WorkerStatusFailed, api.WorkerStatusCanceled, api.WorkerStatusComplete} {
		for _, fault := range []string{"metadata", "parent", "project"} {
			t.Run(string(end)+"/"+fault, func(t *testing.T) {
				ctx := t.Context()
				selector := platform.NewSelector(platform.Config{})
				selector.BudgetFor = func(class adapter.BudgetClass) adapter.BudgetFact {
					return adapter.BudgetFact{Class: class, Limit: 1 << 20, EntryCost: 1}
				}
				selector.Confinement = nil
				f := newLayeredWorkerFixture(t, selector)
				task := f.claim(t)
				q := f.queue
				root := task.WorkspaceRoot
				dir := enginepaths.MetaDirForBranchRoot(root)
				meta, err := workspace.LoadJobMeta(dir)
				testutil.FailErr(t, "read branch", err)
				switch fault {
				case "metadata":
					testutil.FailErr(t, "damage branch record", os.WriteFile(filepath.Join(dir, "state.json"), []byte("{"), 0o600))
				case "parent":
					testutil.FailErr(t, "release live parent layers", f.manager.SettleBranchRuntime(ctx, root, nil).Report())
					orphan := meta
					orphan.ParentCheckpointIDs = []string{"absent"}
					testutil.FailErr(t, "record disconnected parent", workspace.WriteJobMeta(dir, orphan))
				case "project":
					testutil.FailErr(t, "disconnect project", os.Rename(f.source, f.source+".offline"))
				}

				switch end {
				case api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusHeld:
					t.Fatalf("nonterminal outcome %s", end)
				case api.WorkerStatusFailed:
					if won, err := q.Fail(ctx, task, errors.New("interrupted")); !won || err != nil {
						t.Fatalf("fail: won=%v err=%v", won, err)
					}
				case api.WorkerStatusCanceled:
					err := q.Cancel(ctx, task.ID, &api.WorkerResult{Status: "canceled"})
					if (err != nil) != (fault == "metadata") {
						t.Fatalf("cancel: %v", err)
					}
				case api.WorkerStatusComplete:
					won, err := q.Complete(ctx, task, api.WorkerResult{Status: "complete"})
					if fault == "project" {
						if !won || err != nil {
							t.Fatalf("complete disconnected branch: won=%v err=%v", won, err)
						}
					} else if won || err == nil {
						t.Fatalf("accepted unreadable branch: won=%v err=%v", won, err)
					} else if won, err = q.Fail(ctx, task, err); !won || err != nil {
						t.Fatalf("settle failed completion: won=%v err=%v", won, err)
					}
				}

				fresh := NewSQLServices(f.db, 4).Queue
				got, ok, err := fresh.reads.ReadTask(ctx, task.ID)
				if err != nil || !ok || got.WorkspaceRoot != root || got.MergeStatus == api.WorkerMergeStatusPending {
					t.Fatalf("lost or published branch: job=%+v err=%v", got, err)
				}
				assertFileHolds(t, filepath.Join(root, "main.go"), "package main\n")
				if fault == "project" {
					testutil.FailErr(t, "reconnect project", os.Rename(f.source+".offline", f.source))
				} else {
					testutil.FailErr(t, "restore branch record", workspace.WriteJobMeta(dir, meta))
				}
				testutil.FailErr(t, "release runtime", f.manager.SettleBranchRuntime(ctx, root, nil).Report())
				f.reconcileAttachedProject(t)
				changes, err := workspace.InspectBranch(ctx, got.WorkspaceRoot, workspace.ReviewBranch, workspace.BranchEvidence{StateRoot: got.WorkspaceStateRoot})
				if err != nil || len(changes.Paths()) != 0 {
					t.Fatalf("reopen: paths=%v err=%v", changes.Paths(), err)
				}
			})
		}
	}
}

func (f *layeredWorkerFixture) reconcileAttachedProject(t *testing.T) {
	t.Helper()
	removed, err := workspace.ReconcileStaleSandboxes(t.Context(), f.branches, f.source, f.manager.PrepareFolderRelease, workerrecords.New(f.db).ReferencedBranchNames)
	if err != nil || removed != 0 {
		t.Fatalf("reconcile attached project: removed=%d err=%v", removed, err)
	}
}

func TestRejectClearedWorker(t *testing.T) {
	for _, scenario := range []string{"local", "offline", "offline after rejection", "replacement"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			selector := platform.NewSelector(platform.Config{})
			selector.Confinement = nil
			var f *layeredWorkerFixture
			var volume *testvolume.Volume
			if scenario == "offline" || scenario == "offline after rejection" {
				var ran bool
				volume, ran = testvolume.New(t, testvolume.Movable)
				if ran {
					return
				}
				f = layeredWorkerAt(t, selector, volume.Dir(t, "project"), workspace.Filesystem{CloneFile: testvolume.CopyAsClone})
			} else {
				f = newLayeredWorkerFixture(t, selector)
			}
			task := f.claim(t)
			root := task.WorkspaceRoot
			dir := enginepaths.MetaDirForBranchRoot(root)
			testutil.FailErr(t, "edit worker", os.WriteFile(filepath.Join(root, "main.go"), []byte("package change\n"), 0o644))
			if won, err := f.queue.Complete(ctx, task, api.WorkerResult{Status: "complete"}); err != nil || !won {
				t.Fatalf("complete: won=%v err=%v", won, err)
			}
			testbaseline.StageCopyEviction(t, f.manager, root)
			testutil.FailErr(t, "reclaim sealed folder", f.queue.Branches.EvictBranch(ctx, root))
			if _, err := os.Lstat(root); !os.IsNotExist(err) {
				t.Fatalf("cleared folder: %v", err)
			}
			coord, err := f.manager.CheckpointCoordinator()
			testutil.FailErr(t, "open recovery store", err)
			before, err := coord.LoadWorkerJournal(task.ID)
			if err != nil || before.LastPublishedCheckpointID == "" {
				t.Fatalf("sealed journal=%+v err=%v", before, err)
			}
			if volume != nil {
				if enginepaths.WorkerPlacementFolderOf(root) == "" {
					t.Fatal("worker not placed with project")
				}
				if scenario == "offline after rejection" {
					testutil.FailErr(t, "persist rejection", f.promotions.SetMergeStatuses(ctx, []MergeStatusUpdate{{JobID: task.ID, Status: api.WorkerMergeStatusRejected}}))
				}
				volume.Eject(t)
			}
			if scenario == "replacement" {
				testutil.FailErr(t, "replace tree", os.Mkdir(root, 0o700))
				testutil.FailErr(t, "add new work", os.WriteFile(filepath.Join(root, "new"), []byte("unique"), 0o600))
			}
			svc := &MergeService{Queue: f.queue.reads, Branches: f.queue.Branches, Store: f.promotions, Workspace: f.manager, DataDir: t.TempDir()}
			if scenario == "offline" {
				if _, err := svc.PreviewForSession(ctx, task.ParentSessionID, task.ID, "", nil); err == nil {
					t.Fatal("preview used an offline volume")
				}
				if _, err := os.Lstat(root); !os.IsNotExist(err) {
					t.Fatalf("preview wrote to the unmounted location: %v", err)
				}
			}
			if scenario != "offline after rejection" {
				out, err := svc.RejectOverlay(ctx, task.ParentSessionID, task.ID, "discard")
				if err != nil || out.CleanupPending != (scenario != "local") {
					t.Fatalf("rejection: %+v %v", out, err)
				}
			}
			restart := func(wantHolder bool) {
				t.Helper()
				b := NewSQLServices(f.db, 1).Queue.Branches
				b.SetWorkerWorkspaceManager(f.manager)
				_, releaseErr := b.ReleaseDisposedBranches(ctx)
				testutil.FailErr(t, "resume releases", releaseErr)
				names, err := workerrecords.New(f.db).ReferencedBranchNames(ctx)
				testutil.FailErr(t, "read holders", err)
				if _, ok := names[task.ID]; ok != wantHolder {
					t.Fatalf("after restart holders=%v want retained=%v", names, wantHolder)
				}
			}
			if volume != nil {
				restart(true)
				volume.Remount(t)
				if _, err := workspace.LoadJobMeta(dir); err != nil {
					t.Fatalf("lost metadata while offline: %v", err)
				}
			}
			restart(scenario == "replacement")
			after, err := coord.LoadWorkerJournal(task.ID)
			if scenario == "replacement" {
				if err != nil || after.LastPublishedCheckpointID != before.LastPublishedCheckpointID {
					t.Fatalf("retained journal=%+v err=%v", after, err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("journal after rejection=%+v err=%v", after, err)
			}
			_, err = workspace.ReconcileStaleSandboxes(ctx, f.branches, f.source, f.manager.PrepareFolderRelease, workerrecords.New(f.db).ReferencedBranchNames)
			testutil.FailErr(t, "sweep", err)
			if scenario == "replacement" {
				body, err := os.ReadFile(filepath.Join(root, "new"))
				if err != nil || string(body) != "unique" {
					t.Fatalf("replacement contents=%q err=%v", body, err)
				}
			} else if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				t.Fatalf("metadata after release: %v", err)
			}
		})
	}
}

func TestResumeDisposedBranchesAfterUnreadableJob(t *testing.T) {
	ctx := t.Context()
	selector := platform.NewSelector(platform.Config{})
	selector.Confinement = nil
	f := newLayeredWorkerFixture(t, selector)
	abort := func() *api.WorkerTask {
		t.Helper()
		task := f.claim(t)
		testutil.FailErr(t, "disconnect project", os.Rename(f.source, f.source+".offline"))
		if won, err := f.queue.Fail(ctx, task, errors.New("interrupted")); !won || err != nil {
			t.Fatalf("fail: won=%v err=%v", won, err)
		}
		testutil.FailErr(t, "reconnect project", os.Rename(f.source+".offline", f.source))
		assertFileHolds(t, filepath.Join(task.WorkspaceRoot, "main.go"), "package main\n")
		return task
	}
	bad, good, undated := abort(), abort(), abort()
	_, err := f.db.ExecContext(ctx, "UPDATE worker_jobs SET workspace_relpath = '../' || workspace_relpath, created_at = '2000-01-01T00:00:00Z' WHERE id = ?", bad.ID)
	testutil.FailErr(t, "damage first job", err)
	_, err = f.db.ExecContext(ctx, "UPDATE worker_jobs SET completed_at = 'not-a-time' WHERE id = ?", undated.ID)
	testutil.FailErr(t, "damage the date of a job", err)
	q := NewSQLServices(f.db, 1).Queue
	q.Branches.SetWorkerWorkspaceManager(f.manager)
	if _, _, err := q.reads.ReadTask(ctx, bad.ID); err == nil {
		t.Fatal("damaged job could still be read")
	}
	_, releaseErr := q.Branches.ReleaseDisposedBranches(ctx)
	testutil.FailErr(t, "resume cleanup", releaseErr)
	names, err := workerrecords.New(f.db).ReferencedBranchNames(ctx)
	testutil.FailErr(t, "remaining references", err)
	if _, ok := names[bad.ID]; !ok || len(names) != 1 {
		t.Fatalf("remaining holders = %v, want only %s", names, bad.ID)
	}
	assertFileHolds(t, filepath.Join(bad.WorkspaceRoot, "main.go"), "package main\n")
	for _, root := range []string{good.WorkspaceRoot, undated.WorkspaceRoot} {
		if _, err := os.Lstat(root); !os.IsNotExist(err) {
			t.Fatalf("folder %s survived cleanup: %v", root, err)
		}
	}
}

func TestPromotePreservesLaterWorkerEdits(t *testing.T) {
	for _, scenario := range []string{"edited", "replacement", "partial", "conflict"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			selector := platform.NewSelector(platform.Config{})
			selector.Confinement = nil
			f := newLayeredWorkerFixture(t, selector)
			task := f.claim(t)
			path := filepath.Join(task.WorkspaceRoot, "main.go")
			testutil.FailErr(t, "edit worker", os.WriteFile(path, []byte("package sealed\n"), 0o644))
			if won, err := f.queue.Complete(ctx, task, api.WorkerResult{Status: "complete"}); err != nil || !won {
				t.Fatalf("complete: won=%v err=%v", won, err)
			}
			if scenario == "replacement" {
				testbaseline.StageCopyEviction(t, f.manager, task.WorkspaceRoot)
				testutil.FailErr(t, "evict", f.queue.Branches.EvictBranch(ctx, task.WorkspaceRoot))
				testutil.FailErr(t, "replace", os.Mkdir(task.WorkspaceRoot, 0o700))
			}
			testutil.FailErr(t, "write later edit", os.WriteFile(path, []byte("package later\n"), 0o644))
			var in api.PromoteOverlayInput
			switch scenario {
			case "partial":
				testutil.FailErr(t, "remove other file", os.Remove(filepath.Join(task.WorkspaceRoot, "gone.go")))
			case "conflict":
				testutil.FailErr(t, "change project", os.WriteFile(filepath.Join(f.source, "main.go"), []byte("package primary\n"), 0o644))
				testutil.FailErr(t, "break later file", os.WriteFile(path, []byte("package later\nfunc (\n"), 0o644))
				in.Resolutions = []api.WorkerPromoteResolution{{Path: "main.go", Action: api.WorkerPromoteResolutionActionKeepTheirs}}
			}
			q := NewSQLServices(f.db, 1)
			q.Queue.Branches.SetWorkerWorkspaceManager(f.manager)
			svc := &MergeService{Queue: q.Queue.reads, Branches: q.Queue.Branches, Store: q.Promotions, Workspace: f.manager, DataDir: t.TempDir()}
			out, err := svc.PromoteOverlay(ctx, task.ParentSessionID, task.ID, in)
			if scenario == "conflict" {
				assertFileHolds(t, path, "package later\nfunc (\n")
			} else {
				assertFileHolds(t, path, "package later\n")
			}
			if err != nil || out.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("promotion status=%s err=%v", out.Status, err)
			}
			assertFileHolds(t, filepath.Join(f.source, "main.go"), "package sealed\n")
		})
	}
}

func TestCheckpointLeaseBlocksRebuildOfAbsentFolder(t *testing.T) {
	ctx := t.Context()
	f := newLayeredWorkerFixture(t, nil)
	task := f.claim(t)
	task = f.completeWithChange(t, task, func() {
		testutil.FailErr(t, "change file", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte("package saved\n"), 0o644))
	})
	testbaseline.StageCopyEviction(t, f.manager, task.WorkspaceRoot)
	testutil.FailErr(t, "evict result", f.queue.Branches.EvictBranch(ctx, task.WorkspaceRoot))
	svc := newMergeServiceForFixture(t, f)
	lease, err := svc.holdBranch(ctx, ChatResults{}, task)
	testutil.FailErr(t, "hold checkpoint", err)
	defer lease.Release()
	if _, err := os.Lstat(task.WorkspaceRoot); !os.IsNotExist(err) {
		t.Fatalf("absent worker was rebuilt: %v", err)
	}
	if err := workspace.WithExclusiveBranch(task.WorkspaceStateRoot, task.WorkspaceRoot, func() error { return nil }); !errors.Is(err, workspace.ErrBranchInUse) {
		t.Fatalf("cleanup during landing: %v", err)
	}
}

func TestUnreadablePublicationKeepsWorkerAndProject(t *testing.T) {
	for _, fault := range []string{"record", "manifest", "store", "missing store"} {
		for _, decision := range []string{"land", "reject"} {
			t.Run(fault+"/"+decision, func(t *testing.T) {
				ctx := t.Context()
				f := newLayeredWorkerFixture(t, nil)
				task := f.claim(t)
				file := filepath.Join(task.WorkspaceRoot, "main.go")
				task = f.completeWithChange(t, task, func() {
					testutil.FailErr(t, "edit worker", os.WriteFile(file, []byte("package saved\n"), 0o644))
				})
				testutil.FailErr(t, "later edit", os.WriteFile(file, []byte("package later\n"), 0o644))
				dir := enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot)
				meta, err := workspace.LoadJobMeta(dir)
				testutil.FailErr(t, "load publication", err)
				manifest := filepath.Join(meta.CheckpointStoreDir, "checkpoints", meta.LastPublishedCheckpointID, "manifest.json")
				_, err = os.Stat(manifest)
				testutil.FailErr(t, "locate manifest", err)
				broken := manifest
				switch fault {
				case "record":
					broken = filepath.Join(dir, "state.json")
				case "store", "missing store":
					broken = meta.CheckpointStoreDir
				}
				testutil.FailErr(t, "move original", os.Rename(broken, broken+".original"))
				if fault != "missing store" {
					testutil.FailErr(t, "break lookup", os.Symlink(broken, broken))
				}
				svc := newMergeServiceForFixture(t, f)
				_, previewErr := svc.previewForSession(ctx, task.ParentSessionID, task.ID, "summary", nil)
				_, landErr := svc.PromoteOverlay(ctx, task.ParentSessionID, task.ID, api.PromoteOverlayInput{})
				if previewErr == nil || landErr == nil {
					t.Errorf("preview=%v landing=%v", previewErr, landErr)
				}
				want := api.WorkerMergeStatusPending
				if decision == "reject" {
					out, err := svc.RejectOverlay(ctx, task.ParentSessionID, task.ID, "discard")
					if err != nil || !out.CleanupPending {
						t.Fatalf("rejection: %+v %v", out, err)
					}
					want = api.WorkerMergeStatusRejected
				}
				got, ok := f.queue.reads.Get(task.ID)
				if !ok || got.MergeStatus != want || got.WorkspaceRoot != task.WorkspaceRoot {
					t.Fatalf("job after refusal: %+v", got)
				}
				assertFileHolds(t, file, "package later\n")
				assertFileHolds(t, filepath.Join(f.source, "main.go"), "package main\n")
				if fault == "missing store" {
					if _, err := os.Lstat(broken); !os.IsNotExist(err) {
						t.Fatalf("missing store recreated: %v", err)
					}
				} else {
					if target, err := os.Readlink(broken); err != nil || target != broken {
						t.Fatalf("broken record changed: %q %v", target, err)
					}
					testutil.FailErr(t, "remove broken link", os.Remove(broken))
				}
				testutil.FailErr(t, "repair", os.Rename(broken+".original", broken))
				if decision == "reject" {
					removed, err := f.queue.Branches.ReleaseDisposedBranches(ctx)
					if err != nil || removed != 0 {
						t.Fatalf("cleanup over later edits: %d %v", removed, err)
					}
					assertFileHolds(t, file, "package later\n")
					return
				}
				out, err := svc.PromoteOverlay(ctx, task.ParentSessionID, task.ID, api.PromoteOverlayInput{})
				if err != nil || out.Status != api.WorkerMergeStatusMerged {
					t.Fatalf("after repair: %s %v", out.Status, err)
				}
				assertFileHolds(t, file, "package later\n")
				assertFileHolds(t, filepath.Join(f.source, "main.go"), "package saved\n")
			})
		}
	}
}
