package resultlanding

import (
	"context"

	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/pkg/api"
)

// AssessWorkspaceFiles merges files of a result still in its workspace, as every
// answer about such a result does. Without a lineage, no result builds on another.
func (s *MergeService) AssessWorkspaceFiles(ctx context.Context, chat ChatResults, task *api.WorkerTask, files []string) (PromoteAssessment, error) {
	if chat.Lineage == nil {
		chat.Lineage = resultlineage.New(nil, nil)
	}
	return s.reader().assessWorkspaceFiles(ctx, chat, task, files)
}
