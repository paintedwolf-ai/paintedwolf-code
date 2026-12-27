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

type storedPromoteReview struct {
	preview     *checkpoint.PromotionPreview
	shownHashes map[string]string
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

func (r *checkpointReviews) shownHashes(jobID string) map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.byJob[jobID].shownHashes)
}

func (r *checkpointReviews) replace(jobID string, preview *checkpoint.PromotionPreview, shownHashes map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if preview == nil && len(shownHashes) == 0 {
		delete(r.byJob, jobID)
		return
	}
	if r.byJob == nil {
		r.byJob = make(map[string]storedPromoteReview)
	}
	r.byJob[jobID] = storedPromoteReview{
		preview:     preview,
		shownHashes: maps.Clone(shownHashes),
	}
}

func (r *checkpointReviews) mergeShown(jobID string, preview *checkpoint.PromotionPreview, shownHashes map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cur := r.byJob[jobID]
	if preview != nil {
		cur.preview = preview
	}
	if len(shownHashes) > 0 {
		if cur.shownHashes == nil {
			cur.shownHashes = make(map[string]string, len(shownHashes))
		}
		maps.Copy(cur.shownHashes, shownHashes)
	}
	if cur.preview == nil && len(cur.shownHashes) == 0 {
		delete(r.byJob, jobID)
		return
	}
	if r.byJob == nil {
		r.byJob = make(map[string]storedPromoteReview)
	}
	r.byJob[jobID] = cur
}

func (a PromoteAssessment) shownProjectHashes() map[string]string {
	if len(a.primary) == 0 {
		return nil
	}
	hashes := make(map[string]string, len(a.primary))
	for path, snap := range a.primary {
		if !snap.unread && snap.exists {
			hashes[path] = sha256HexBytes(snap.content)
		}
	}
	if len(hashes) == 0 {
		return nil
	}
	return hashes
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
