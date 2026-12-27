package verification

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) WorkerRevision(ctx context.Context, task *api.WorkerTask) workercompletion.SourceRevision {
	if task == nil {
		return workercompletion.SourceRevision{}
	}
	revision, root := m.Revision(ctx, task.WorkspaceRoot)
	return workercompletion.SourceRevision{Revision: revision, RootDigest: root}
}

// SettledWorkerChecks runs under the worker settlement lock. Reading the
// records first avoids surveying the folder when nothing can be compared.
func (m *Service) SettledWorkerChecks(ctx context.Context, task *api.WorkerTask) (workercompletion.SourceRevision, []string) {
	var empty workercompletion.SourceRevision
	if task.ChildSessionID == "" || m.transcript == nil {
		return empty, nil
	}
	messages, err := m.transcript.GetWorkerJobMessages(ctx, task.ChildSessionID, task.ID)
	if err != nil {
		slog.WarnContext(ctx, "worker transcript unavailable at settlement", "job_id", task.ID, "error", err)
		return empty, nil
	}
	runs, err := m.WorkerSourceRuns(ctx, task.ChildSessionID)
	if err != nil {
		slog.WarnContext(ctx, "worker checks unavailable at settlement", "job_id", task.ID, "error", err)
		return empty, nil
	}
	proof := workercompletion.BuildWorkerCompletionProof(messages, empty)
	command := m.SourceVerifyCommand(ctx, task.WorkspacePath)
	proof.DeclaredCommand = &command
	proof = proof.WithJobSourceRuns(task.ID, messages, runs)
	ids, canCompare := proof.CheckIDs()
	if !canCompare || ctx.Err() != nil {
		return empty, nil
	}
	revision, digest := m.SettledRevision(ctx, task.WorkspaceRoot)
	if ctx.Err() != nil || revision == "" || digest == "" {
		return empty, nil
	}
	return workercompletion.SourceRevision{Revision: revision, RootDigest: digest}, ids
}
