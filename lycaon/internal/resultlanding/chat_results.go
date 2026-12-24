package resultlanding

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// ChatResults is the write results of one chat, read at one moment.
type ChatResults struct {
	SessionID string
	*resultlineage.Lineage
	// open holds what was read of the other open results. Without it, they are
	// read again for every comparison.
	open *openResults
}

func (c ChatResults) landed(jobIDs ...string) ChatResults {
	c.Lineage, c.open = c.Landed(jobIDs...), &openResults{}
	return c
}

func (s *MergeService) readResults(ctx context.Context, task *api.WorkerTask) (ChatResults, error) {
	if s.Branches == nil {
		return ChatResults{}, errors.New("merge service has no worker branches")
	}
	lineage, err := s.Branches.Lineage(ctx, task.ProjectID, task.ParentSessionID)
	return ChatResults{SessionID: task.ParentSessionID, Lineage: lineage, open: &openResults{}}, err
}

// settledResults reads the chat's results once no landing that shares changes
// with task is unfinished. The caller holds the promote lock, under which a
// landing found applying was interrupted.
func (s *MergeService) settledResults(ctx context.Context, task *api.WorkerTask) (ChatResults, error) {
	chat, err := s.readResults(ctx, task)
	if err != nil {
		return ChatResults{}, err
	}
	landings, err := chat.Landings(task.ID)
	if err != nil {
		return ChatResults{}, err
	}
	for _, jobID := range landings {
		other, ok := s.Queue.Get(jobID)
		if !ok || other == nil {
			return ChatResults{}, fmt.Errorf("job %s of an unfinished landing is gone", jobID)
		}
		reclaimed, err := s.reclaimOrphanedApply(ctx, other, jobID)
		if err != nil {
			return ChatResults{}, err
		}
		if !reclaimed {
			return ChatResults{}, s.rejectForObstacle(ctx, task.ID, &resultlineage.Obstacle{Block: resultlineage.BlockLanding, JobID: jobID})
		}
	}
	if len(landings) == 0 {
		return chat, nil
	}
	return s.readResults(ctx, task)
}

// landableResults is settledResults for a result that is to land with what it
// carries. It refuses one that cannot.
func (s *MergeService) landableResults(ctx context.Context, task *api.WorkerTask) (ChatResults, error) {
	chat, err := s.settledResults(ctx, task)
	if err != nil {
		return ChatResults{}, err
	}
	line, err := chat.Of(task.ID)
	if err != nil {
		return ChatResults{}, err
	}
	if line.Obstacle != nil {
		return ChatResults{}, s.rejectForObstacle(ctx, task.ID, line.Obstacle)
	}
	return chat, nil
}

// rejectForObstacle names both results by handle, the form other calls accept.
func (s *MergeService) rejectForObstacle(ctx context.Context, jobID string, obstacle *resultlineage.Obstacle) error {
	data := map[string]any{"job_id": jobID}
	if obstacle.JobID != "" {
		if base := worker.OverlayHandles(ctx, s.Names, []string{obstacle.JobID}); len(base) > 0 {
			data["base_overlay_id"] = base[0]
		}
	}
	switch obstacle.Block {
	case resultlineage.BlockRefused:
		return s.reject(ctx, policycode.OverlayPromoteParentRejected, data)
	case resultlineage.BlockLanding:
		return s.reject(ctx, policycode.OverlayPromoteParentLanding, data)
	case resultlineage.BlockUnknown:
		return s.reject(ctx, policycode.OverlayPromoteParentUnrecorded, data)
	default:
		return fmt.Errorf("unknown landing obstacle %q", obstacle.Block)
	}
}
