package session

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// The branch already exists. Only the manager that made it can check its folder.
type preparedWorker struct{ *workspace.Manager }

func (preparedWorker) ClaimWorkerBranch(context.Context, string) (*api.WorkerTask, error) {
	return nil, errors.New("unexpected second claim")
}

func (preparedWorker) ReviewsWorker(context.Context, *api.WorkerTask) (bool, error) {
	return false, errors.New("unexpected review lookup")
}

func preparedWorkerService(t *testing.T, manager *workspace.Manager) *workerworkspace.Service {
	t.Helper()
	service := workerworkspace.New(nil, nil, newBranchWorkspace)
	service.SetBranches(preparedWorker{manager})
	t.Cleanup(manager.CloseRecovery)
	t.Cleanup(service.Close)
	return service
}
