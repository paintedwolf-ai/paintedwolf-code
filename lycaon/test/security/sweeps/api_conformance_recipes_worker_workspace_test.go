package sweeps

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// sessionPrepareWorkerJobWorkspace asks for the workspace of a write worker
// bound to its own branch on the workflow chat. The worker is canceled once
// bound, so no pending writer holds the project's roots for later probes.
func sessionPrepareWorkerJobWorkspace(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat, err := sessionWorkflowChat(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	id, err := sessionOnce(s, "workspace-worker", func() (string, error) {
		id, err := sessionBranchWorker(ctx, s, chat)
		if err != nil {
			return "", err
		}
		return id, s.host.Workers.Queue.Cancel(ctx, id, nil)
	})
	if err != nil {
		return successInputs{}, err
	}
	return successInputs{params: map[string]string{"id": chat, "worker_id": id}}, nil
}

// sessionPrepareRestoreWorkerWorkspace restores a branch worker's workspace
// while its tree is on disk, which answers restored: false. A canceled job's
// branch is cleared, so this worker is held instead: it keeps its branch and
// is never claimed. sessionSettleRestoreWorker cancels it once restore answers,
// so it holds no project root for later probes.
func sessionPrepareRestoreWorkerWorkspace(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat, err := sessionWorkflowChat(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	id, err := sessionOnce(s, "restore-worker", func() (string, error) {
		id, err := sessionBranchWorker(ctx, s, chat)
		if err != nil {
			return "", err
		}
		return id, s.host.Workers.Queue.Hold(ctx, id)
	})
	if err != nil {
		return successInputs{}, err
	}
	task, ok := s.host.Workers.Queue.Get(id)
	if !ok {
		return successInputs{}, errors.New("the branch worker is not queued")
	}
	key := workerworkspace.Key(s.fixture.project.ID, task.WorkerRecordID, task.ID)
	return successInputs{params: map[string]string{"id": chat, "workspace_key": key}}, nil
}

func sessionSettleRestoreWorker(s *conformanceSweep) {
	cached, ok := s.memo.load("session:restore-worker")
	if !ok || s.host == nil {
		return
	}
	testutil.FailErr(s.fixture.t, "cancel the restore worker", s.host.Workers.Queue.Cancel(s.fixture.t.Context(), cached.(string), nil))
}

// sessionBranchWorker queues a write worker and binds it to a branch whose
// topology names the fixture project's primary root. The caller settles it.
func sessionBranchWorker(ctx context.Context, s *conformanceSweep, chat string) (string, error) {
	if len(s.fixture.project.Roots) == 0 {
		return "", errors.New("the fixture project has no root")
	}
	primary := s.fixture.project.Roots[0]
	dataDir := db.DataDir(s.host.DB)
	branches := enginepaths.WorkerBranchesRootUnder(dataDir)
	if err := os.MkdirAll(branches, 0o700); err != nil {
		return "", err
	}
	branch, err := os.MkdirTemp(branches, "conformance-")
	if err != nil {
		return "", err
	}
	meta := workspace.JobMeta{
		Roots:            []workspace.JobMetaRoot{{ID: primary.ID, Label: primary.Label, Path: s.fixture.projectDir, IsPrimary: true}},
		SnapshotComplete: true,
	}
	if err := workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), meta); err != nil {
		return "", err
	}
	id, err := s.host.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt: "conformance", Brief: "conformance", ParentSessionID: chat, ProjectID: s.fixture.project.ID,
		WorkspaceRootID: primary.ID, WorkspacePath: s.fixture.projectDir, WorkspaceRoot: branch, AgentType: "implementer",
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	if err != nil {
		return "", err
	}
	roots, err := workspace.LoadBranchRoots(branch)
	if err != nil {
		return "", err
	}
	baselines := workspacebaseline.New(s.host.DB, sourceblob.New(filepath.Join(dataDir, "source-content")), filepath.Join(dataDir, "worker-baselines"))
	baseline, err := baselines.Capture(ctx, id, workspacebaseline.Branch(roots, branch))
	if err != nil {
		return "", err
	}
	bound, err := worker.NewSQLStore(s.host.DB).SetWorkerWorkspace(ctx, id, branch, baseline)
	if err != nil {
		return "", err
	}
	if !bound {
		return "", errors.New("the worker branch was not bound")
	}
	return id, nil
}
