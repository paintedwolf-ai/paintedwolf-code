package resultlanding

import (
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/pkg/api"
)

// checkpointReviews holds, for each previewed result, the checkpoint and the
// project files a landing must still find.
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

// promotionCheckpointID names the checkpoint a job's result is stored in, or
// nothing for a result still in its workspace. A reviewed result keeps the
// checkpoint that was reviewed.
func promotionCheckpointID(task *api.WorkerTask, review *checkpoint.PromotionPreview) (string, error) {
	if review != nil {
		return review.CheckpointID, nil
	}
	_, manifest, _, err := session.OpenTaskCheckpointStore(task, "")
	return strings.TrimSpace(manifest.CheckpointID), err
}
