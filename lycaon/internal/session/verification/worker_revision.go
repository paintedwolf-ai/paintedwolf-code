package verification

import (
	"context"
	"errors"
	"log/slog"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) WorkerRevision(ctx context.Context, task *api.WorkerTask) workercompletion.SourceRevision {
	if task == nil {
		return workercompletion.SourceRevision{}
	}
	revision, root := m.Revision(ctx, task.WorkspaceRoot)
	return workercompletion.SourceRevision{Revision: revision, RootDigest: root}
}

// WorkerJobChecks joins both sources of terminal results without surveying
// the folder. Delivery and closeout can only compare them to the saved pair.
func (m *Service) WorkerJobChecks(ctx context.Context, task *api.WorkerTask) (workercompletion.WorkerCompletionProof, error) {
	var empty workercompletion.WorkerCompletionProof
	if task.ChildSessionID == "" || task.ID == "" || m.transcript == nil {
		return empty, errors.New("worker check history unavailable")
	}
	messages, err := m.transcript.GetWorkerJobMessages(ctx, task.ChildSessionID, task.ID)
	if err != nil {
		return empty, err
	}
	runs, err := m.WorkerSourceRuns(ctx, task.ChildSessionID)
	if err != nil {
		return empty, err
	}
	delivery, err := workerdeliveries.Find(ctx, m.deliveries, task.ID)
	if err != nil {
		return empty, err
	}
	proof := workercompletion.BuildWorkerCompletionProof(ctx, messages, delivery, workercompletion.SourceRevision{})
	command := m.SourceVerifyCommand(ctx, task.WorkspacePath)
	proof.DeclaredCommand = &command
	return proof.WithJobSourceRuns(task.ID, messages, runs), nil
}

// SettledWorkerChecks runs under the worker settlement lock. Reading the
// records first avoids surveying the folder when nothing can be compared.
func (m *Service) SettledWorkerChecks(ctx context.Context, task *api.WorkerTask) (workercompletion.SourceRevision, []string, error) {
	var empty workercompletion.SourceRevision
	proof, err := m.WorkerJobChecks(ctx, task)
	if err != nil {
		slog.WarnContext(ctx, "worker checks unavailable at settlement", "job_id", task.ID, "error", err)
		return empty, nil, err
	}
	ids, canCompare := proof.CheckIDs()
	if err := ctx.Err(); err != nil {
		return empty, nil, err
	}
	if !canCompare {
		return empty, nil, nil
	}
	revision, digest := m.SettledRevision(ctx, task.WorkspaceRoot)
	if err := ctx.Err(); err != nil {
		return empty, nil, err
	}
	if revision == "" || digest == "" {
		return empty, nil, nil
	}
	return workercompletion.SourceRevision{Revision: revision, RootDigest: digest}, ids, nil
}
