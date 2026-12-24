package worker

import (
	"errors"
	"fmt"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/pkg/api"
)

// errResultHasNoCheckpoint refuses to land a result from a workspace whose last checkpoint belongs to
// another round.
var errResultHasNoCheckpoint = errors.New("worker result has no checkpoint of its own")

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

func promotionCheckpointID(task *api.WorkerTask, review *checkpoint.PromotionPreview) (string, error) {
	if review != nil {
		return review.CheckpointID, nil
	}
	_, manifest, ok, err := session.OpenTaskCheckpointStore(task, "")
	if err == nil && !ok && session.CheckpointStoreDirForTask(task) != "" {
		return "", fmt.Errorf("%w: %s", errResultHasNoCheckpoint, task.ID)
	}
	return manifest.CheckpointID, err
}
