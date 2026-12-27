package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type brokenBinding struct {
	earlierFormatBranches
	problem string
	root    string
}

func (b *brokenBinding) CreateWorkerBranch(ctx context.Context, roots []projectroot.RootRef, active, job string) (*workspace.Binding, workspace.SandboxLayout, error) {
	binding, layout, err := b.earlierFormatBranches.CreateWorkerBranch(ctx, roots, active, job)
	if err != nil {
		return nil, layout, err
	}
	b.root = binding.Root
	dir := enginepaths.MetaDirForBranchRoot(b.root)
	record := filepath.Join(dir, enginepaths.WorkerRecord.Name())
	switch b.problem {
	case "missing":
		err = os.Remove(record)
	case "damaged":
		err = os.WriteFile(record, []byte("{"), 0600)
	case "unfinished":
		err = workspace.WriteJobMeta(dir, workspace.JobMeta{Roots: []workspace.JobMetaRoot{{ID: roots[0].ID, Label: roots[0].Label, Path: roots[0].Path, IsPrimary: true}}})
	case "manifest directory":
		err = os.Mkdir(enginepaths.StatManifestForBranchRoot(b.root), 0700)
	}
	return binding, layout, err
}

func TestClaimRefusesUnprovenFolderFormat(t *testing.T) {
	for _, problem := range []string{"missing", "damaged", "unfinished", "manifest directory"} {
		t.Run(problem, func(t *testing.T) {
			f := layeredWorkerAt(t, nil, t.TempDir(), workspace.Filesystem{})
			b := &brokenBinding{earlierFormatBranches: earlierFormatBranches{f.manager}, problem: problem}
			q := f.queue
			q.Branches.SetWorkerWorkspaceManager(b)
			ctx := t.Context()
			id, err := f.queue.Enqueue(t.Context(), api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.source, WorkspaceRootID: "root-id",
				Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go"}},
				AgentType: "implementer", Prompt: "Update main.go", Brief: "Update main.go",
			})
			testutil.FailErr(t, "Enqueue", err)
			_, err = f.queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "ClaimNext", err)

			if _, err = q.Branches.ClaimWorkerBranch(ctx, id); !errors.Is(err, ErrWorkerBranchClaimFailed) || b.root == "" {
				t.Fatalf("claim with %s: root=%q err=%v", problem, b.root, err)
			}
			store := q.Branches.store
			if won, err := store.SetWorkerWorkspace(ctx, id, b.root, ""); won || err == nil {
				t.Fatalf("bound without proof: won=%v err=%v", won, err)
			}
			row, ok, err := store.readTask(ctx, id)
			if err != nil || !ok || row.WorkspaceRoot != "" || row.WorkspaceBaselinePath != "" {
				t.Fatalf("unexpected workspace binding: task=%+v found=%v err=%v", row, ok, err)
			}
			assertFileHolds(t, filepath.Join(b.root, "main.go"), "package main\n")
		})
	}
}
