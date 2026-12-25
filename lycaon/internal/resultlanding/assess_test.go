package resultlanding

import (
	"context"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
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

// JudgeOpen judges tasks as the open results of a chat, none of which builds on
// another unless the service has worker branches that say so.
func (s *MergeService) JudgeOpen(ctx context.Context, sessionID string, tasks []api.WorkerTask) (map[string]overlayplan.Judged, error) {
	open := promotionstate.Open{SessionID: sessionID, Tasks: tasks, Roots: map[string][]projectroot.RootRef{}}
	var results []resultlineage.Result
	var ids []string
	for i := range tasks {
		open.Roots[tasks[i].ID] = s.reader().taskRootRefs(ctx, &tasks[i])
		results = append(results, resultlineage.Result{JobID: tasks[i].ID, Status: tasks[i].MergeStatus})
		ids = append(ids, tasks[i].ID)
	}
	open.Lineage = resultlineage.New(results, nil)
	if s.Branches != nil && len(tasks) > 0 {
		chat, err := s.readResults(ctx, &tasks[0])
		if err != nil {
			return nil, err
		}
		open.Lineage = chat.Lineage
	}
	return s.Judge(ctx, open, ids)
}

// openOrders orders a result among those the service lists.
type openOrders struct{ merge *MergeService }

func (o openOrders) Judged(ctx context.Context, sessionID, jobID string) (overlayplan.Judged, bool, error) {
	tasks, err := o.merge.Sessions.ListPendingOverlayPromote(ctx, sessionID)
	if err != nil {
		return overlayplan.Judged{}, false, err
	}
	judged, err := o.merge.JudgeOpen(ctx, sessionID, tasks)
	out, ok := judged[jobID]
	return out, ok, err
}
