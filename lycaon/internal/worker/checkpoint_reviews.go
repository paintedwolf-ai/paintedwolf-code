package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/pkg/api"
)

type shownFileState struct {
	projectExists bool
	projectHash   string
	hasWorker     bool
	workerExists  bool
	workerHash    string
}

func (s shownFileState) matches(projectExists bool, project []byte, live *liveLanding) bool {
	if s.projectExists != projectExists {
		return false
	}
	if projectExists && s.projectHash != sha256HexBytes(project) {
		return false
	}
	if s.hasWorker {
		if live == nil || s.workerExists != live.worker.exists {
			return false
		}
		if live.worker.exists && s.workerHash != sha256HexBytes(live.worker.content) {
			return false
		}
	}
	return true
}

type storedPromoteReview struct {
	preview *checkpoint.PromotionPreview
	shown   map[string]shownFileState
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

func (r *checkpointReviews) shownFiles(jobID string) map[string]shownFileState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.byJob[jobID].shown)
}

func (r *checkpointReviews) replace(jobID string, preview *checkpoint.PromotionPreview, shown map[string]shownFileState) {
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

func (r *checkpointReviews) mergeShown(jobID string, preview *checkpoint.PromotionPreview, shown map[string]shownFileState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cur := r.byJob[jobID]
	if preview != nil {
		cur.preview = preview
	}
	if len(shown) > 0 {
		if cur.shown == nil {
			cur.shown = make(map[string]shownFileState, len(shown))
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

func (a PromoteAssessment) shownFiles() map[string]shownFileState {
	if len(a.primary) == 0 {
		return nil
	}
	shown := make(map[string]shownFileState, len(a.primary))
	for path, snap := range a.primary {
		if snap.unread {
			continue
		}
		live := a.live[path]
		if !snap.exists && live == nil {
			continue
		}
		state := shownFileState{projectExists: snap.exists}
		if snap.exists {
			state.projectHash = sha256HexBytes(snap.content)
		}
		if live != nil {
			state.hasWorker = true
			state.workerExists = live.worker.exists
			if live.worker.exists {
				state.workerHash = sha256HexBytes(live.worker.content)
			}
		}
		shown[path] = state
	}
	if len(shown) == 0 {
		return nil
	}
	return shown
}

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func promotionCheckpointID(ctx context.Context, task *api.WorkerTask, review *checkpoint.PromotionPreview) (string, error) {
	if review != nil {
		return review.SourceCheckpointID(), nil
	}
	_, manifest, _, err := session.OpenTaskCheckpointStore(ctx, task, "")
	return manifest.CheckpointID, err
}
