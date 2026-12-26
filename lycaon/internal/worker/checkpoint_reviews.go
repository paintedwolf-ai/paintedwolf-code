package worker

import (
	"sync"

	"github.com/lycaon/lycaon/internal/session"
)

type checkpointReviews struct {
	mu    sync.Mutex
	byJob map[string]*session.TaskCheckpointReview
}

func (r *checkpointReviews) get(jobID string) *session.TaskCheckpointReview {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byJob[jobID]
}

func (r *checkpointReviews) replace(jobID string, preview *session.TaskCheckpointReview) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if preview == nil {
		delete(r.byJob, jobID)
		return
	}
	if r.byJob == nil {
		r.byJob = make(map[string]*session.TaskCheckpointReview)
	}
	r.byJob[jobID] = preview
}
