package worker

import (
	"context"
	"maps"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/pkg/api"
)

type checkpointReviews struct {
	mu    sync.Mutex
	byJob map[string]*checkpoint.PromotionPreview
}

func (r *checkpointReviews) get(jobID string) *checkpoint.PromotionPreview {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byJob[jobID]
}

func (r *checkpointReviews) replace(jobID string, preview *checkpoint.PromotionPreview) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if preview == nil {
		delete(r.byJob, jobID)
		return
	}
	if r.byJob == nil {
		r.byJob = make(map[string]*checkpoint.PromotionPreview)
	}
	r.byJob[jobID] = preview
}

// A filtered checkpoint preview still observes the entire target tree.
func sameReviewedTargets(previous, current *checkpoint.PromotionPreview) bool {
	return previous != nil && current != nil && previous.CheckpointID == current.CheckpointID &&
		maps.Equal(previous.TargetObservations, current.TargetObservations)
}

func promotionCheckpointID(ctx context.Context, task *api.WorkerTask, review *checkpoint.PromotionPreview) (string, error) {
	if review != nil {
		return review.CheckpointID, nil
	}
	_, manifest, _, err := session.OpenTaskCheckpointStore(ctx, task, "")
	return manifest.CheckpointID, err
}
