package worker

import (
	"context"
	"crypto/sha256"
	"io/fs"
	"sync"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/pkg/api"
)

// previewTarget is what a preview observed at one path of the project.
type previewTarget struct {
	exists bool
	mode   fs.FileMode
	sum    [sha256.Size]byte
}

func observedTarget(content []byte, exists bool, mode fs.FileMode) previewTarget {
	if !exists {
		return previewTarget{}
	}
	return previewTarget{exists: true, mode: mode.Perm(), sum: sha256.Sum256(content)}
}

// previewRecord is the latest preview of one result: what it found and the
// project files it found it against.
type previewRecord struct {
	id       string
	clean    []string
	conflict []string
	targets  map[string]previewTarget
}

type previewRecords struct {
	mu    sync.Mutex
	byJob map[string]previewRecord
}

func (r *previewRecords) record(jobID string, assessment PromoteAssessment) {
	rec := previewRecord{
		id: "preview-" + uuid.NewString(), clean: append([]string(nil), assessment.CleanPaths...),
		targets: make(map[string]previewTarget, len(assessment.primary)),
	}
	for _, c := range assessment.Conflicts {
		rec.conflict = append(rec.conflict, c.Path)
	}
	for path, at := range assessment.primary {
		rec.targets[path] = observedTarget(at.content, at.exists, at.mode)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byJob == nil {
		r.byJob = map[string]previewRecord{}
	}
	r.byJob[jobID] = rec
}

func (r *previewRecords) get(jobID string) (previewRecord, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.byJob[jobID]
	return rec, ok
}

func (r *previewRecords) drop(jobID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.byJob, jobID)
}

// PreviewFindings is what a result's latest preview found, by display path.
type PreviewFindings struct {
	ID              string
	Clean, Conflict []string
	// Current reports that every project file the preview read is unchanged.
	Current bool
}

// PreviewFindings returns the latest preview of a job's result. It reads the
// previewed files to judge currency and never runs a preview.
func (s *MergeService) PreviewFindings(ctx context.Context, task *api.WorkerTask) (PreviewFindings, bool) {
	if s == nil || task == nil {
		return PreviewFindings{}, false
	}
	rec, ok := s.previews.get(task.ID)
	if !ok {
		return PreviewFindings{}, false
	}
	out := PreviewFindings{ID: rec.id, Clean: rec.clean, Conflict: rec.conflict, Current: true}
	promote := PromoteRootsForTask(task, s.taskRootRefs(ctx, task))
	for path, then := range rec.targets {
		identity, err := promote.locateIdentity(task, path)
		if err != nil {
			out.Current = false
			break
		}
		content, exists, mode, err := readOptionalPromoteFile(identity.Primary)
		if err != nil || observedTarget(content, exists, mode) != then {
			out.Current = false
			break
		}
	}
	return out, true
}
