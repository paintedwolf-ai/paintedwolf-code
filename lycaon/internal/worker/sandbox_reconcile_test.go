package worker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/testutil"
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
				f.manager.WithRecovery(openFixtureRecovery(t, f.branches))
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
					testutil.FailErr(t, "release live parent layers", f.manager.SettleBranchRuntime(ctx, task.ID, root))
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
				testutil.FailErr(t, "release runtime", f.manager.SettleBranchRuntime(ctx, task.ID, root))
				f.reconcileAttachedProject(t)
				changes, err := workspace.InspectBranch(ctx, got.WorkspaceRoot, workspace.ReviewBranch, workspace.BranchEvidence{})
				if err != nil || len(changes.Paths) != 0 {
					t.Fatalf("reopen: paths=%v err=%v", changes.Paths, err)
				}
			})
		}
	}
}

func (f *layeredWorkerFixture) reconcileAttachedProject(t *testing.T) {
	t.Helper()
	removed, err := workspace.ReconcileStaleSandboxes(t.Context(), f.branches, f.source, f.manager.SettleBranchRuntime, workerrecords.New(f.db).ReferencedBranchNames)
	if err != nil || removed != 0 {
		t.Fatalf("reconcile attached project: removed=%d err=%v", removed, err)
	}
}
