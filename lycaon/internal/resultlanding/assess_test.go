package resultlanding

import (
	"context"

	"github.com/lycaon/lycaon/pkg/api"
)

// AssessWorkspaceFiles merges files of a result still in its workspace, as every
// answer about such a result does.
func (s *MergeService) AssessWorkspaceFiles(ctx context.Context, chat ChatResults, task *api.WorkerTask, files []string) (PromoteAssessment, error) {
	return s.reader().assessWorkspaceFiles(ctx, chat, task, files)
}
