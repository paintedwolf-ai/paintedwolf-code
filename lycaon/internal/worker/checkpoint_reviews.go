package worker

import (
	"context"
	"maps"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/pkg/api"
)

type reviewedFileObservations struct {
	project   promotePrimarySnapshot
	folder    *liveLanding
	hasWorker bool
	worker    promotePrimarySnapshot
}

func (o reviewedFileObservations) matches(project promotePrimarySnapshot, live *liveLanding) bool {
	if o.folder != nil {
		return live != nil && live.entryOnly && o.folder.projectEntry.matches(live.projectEntry) && o.folder.workerEntry.matches(live.workerEntry)
	}
	if !o.project.matches(project) {
		return false
	}
	if o.hasWorker {
		if live == nil || !o.worker.matches(live.worker) {
			return false
		}
	}
	return true
}

type storedPromoteReview struct {
	preview *checkpoint.PromotionPreview
	shown   map[string]reviewedFileObservations
}

type checkpointReviews struct {
	mu    sync.Mutex
	byJob map[string]storedPromoteReview
}

func (r *checkpointReviews) get(jobID string) *checkpoint.PromotionPreview {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byJob[jobID].preview
}

func (r *checkpointReviews) shownFiles(jobID string) map[string]reviewedFileObservations {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.byJob[jobID].shown)
}

func (r *checkpointReviews) replace(jobID string, preview *checkpoint.PromotionPreview, shown map[string]reviewedFileObservations) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if preview == nil && len(shown) == 0 {
		delete(r.byJob, jobID)
		return
	}
	if r.byJob == nil {
		r.byJob = make(map[string]storedPromoteReview)
	}
	r.byJob[jobID] = storedPromoteReview{
		preview: preview,
		shown:   maps.Clone(shown),
	}
}

func (r *checkpointReviews) mergeShown(jobID string, preview *checkpoint.PromotionPreview, shown map[string]reviewedFileObservations) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cur := r.byJob[jobID]
	if preview != nil {
		cur.preview = preview
	}
	if len(shown) > 0 {
		if cur.shown == nil {
			cur.shown = make(map[string]reviewedFileObservations, len(shown))
		}
		maps.Copy(cur.shown, shown)
	}
	if cur.preview == nil && len(cur.shown) == 0 {
		delete(r.byJob, jobID)
		return
	}
	if r.byJob == nil {
		r.byJob = make(map[string]storedPromoteReview)
	}
	r.byJob[jobID] = cur
}

func (a PromoteAssessment) shownFiles() map[string]reviewedFileObservations {
	if len(a.primary) == 0 {
		return nil
	}
	shown := make(map[string]reviewedFileObservations, len(a.primary))
	for path, snap := range a.primary {
		if snap.unread {
			continue
		}
		live := a.live[path]
		if !snap.exists && live == nil {
			continue
		}
		obs := reviewedFileObservations{project: snap.withoutBody()}
		if live != nil && live.entryOnly {
			obs.folder = live
		} else if live != nil {
			obs.hasWorker = true
			obs.worker = live.worker.withoutBody()
		}
		shown[path] = obs
	}
	if len(shown) == 0 {
		return nil
	}
	return shown
}

func promotionCheckpointID(ctx context.Context, task *api.WorkerTask, review *checkpoint.PromotionPreview) (string, error) {
	if review != nil {
		return review.SourceCheckpointID(), nil
	}
	_, manifest, _, err := session.OpenTaskCheckpointStore(ctx, task, "")
	return manifest.CheckpointID, err
}
