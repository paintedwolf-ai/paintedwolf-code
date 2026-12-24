package worker

import (
	"context"
	"crypto/sha256"
	"io/fs"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

// previewTarget is what a preview observed at one project file.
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

// recordPreview keeps what a preview of a result found, with what it found it
// against. A preview of some of the files the result changes says nothing of the
// others, so it changes only the status of its paths.
func (s *MergeService) recordPreview(ctx context.Context, chat ChatResults, task *api.WorkerTask, out *api.WorkerMergeResult, assessment PromoteAssessment, changed []string) {
	if s.Reconcile == nil {
		return
	}
	whole := assessment.covers(changed)
	if rows := promotionstate.NormalizePromotePathStatusRows(out.PathStatus); len(rows) > 0 {
		s.Reconcile.RecordPromotePathStatus(chat.SessionID, task.ID, rows, whole)
	}
	if !whole {
		return
	}
	order, after, before, _ := aggregateOverlayPromoteOrder(assessment.PathOrders)
	found := overlayplan.PreviewSnapshot{
		ID: "preview-" + uuid.NewString(), PromoteOrder: order, PromoteAfter: after, BlockedBy: before, CleanPaths: assessment.CleanPaths,
	}
	for _, c := range assessment.Conflicts {
		found.ConflictPaths = append(found.ConflictPaths, c.Path)
	}
	project := projectUnchanged(task, assessment, s.taskRootRefs(ctx, task))
	rivals := s.rivalsUnchanged(ctx, chat, task, slices.Collect(maps.Keys(assessment.primary)))
	s.Reconcile.RecordPreview(chat.SessionID, task.ID, found, func(ctx context.Context) bool { return project() && rivals(ctx) })
}

// changedFiles leaves out the folders among the paths a result changes. They
// land with the files in them, so naming every file names the whole result.
func changedFiles(paths []string, entries []workercompletion.ChangedEntry) []string {
	folders := map[string]bool{}
	for _, entry := range entries {
		if entry.Kind == workercompletion.ChangedEntryKindDirectory {
			folders[entry.Path] = true
		}
	}
	return slices.DeleteFunc(slices.Clone(paths), func(path string) bool { return folders[path] })
}

// covers reports whether each of paths was assessed.
func (a PromoteAssessment) covers(paths []string) bool {
	assessed := make(map[string]bool, len(a.CleanPaths)+len(a.Conflicts))
	for _, path := range a.CleanPaths {
		assessed[path] = true
	}
	for _, conflict := range a.Conflicts {
		assessed[conflict.Path] = true
	}
	return !slices.ContainsFunc(paths, func(path string) bool { return !assessed[path] })
}

// rivalsUnchanged reports, whenever it is asked, whether the open results that
// change any of paths are those that did when it was made.
func (s *MergeService) rivalsUnchanged(ctx context.Context, chat ChatResults, task *api.WorkerTask, paths []string) func(context.Context) bool {
	open, rivals, err := s.rivals(ctx, chat, task.ID, paths, nil)
	if err != nil {
		slog.WarnContext(ctx, "list the results a preview is compared with", "job_id", task.ID, "error", err)
		return func(context.Context) bool { return false }
	}
	return func(ctx context.Context) bool {
		chat, err := s.readResults(ctx, task)
		if err != nil {
			return false
		}
		_, now, err := s.rivals(ctx, chat, task.ID, paths, open)
		if err != nil {
			return false
		}
		return slices.Equal(now, rivals)
	}
}

// rivals lists the open results and those that change any of paths. A stored
// result never changes, so known answers for the ones it names.
func (s *MergeService) rivals(ctx context.Context, chat ChatResults, jobID string, paths []string, known map[string]bool) (open map[string]bool, rivals []string, err error) {
	if s.Sessions == nil {
		return nil, nil, nil
	}
	tasks, err := s.Sessions.ListPendingOverlayPromote(ctx, chat.SessionID)
	if err != nil {
		return nil, nil, err
	}
	open = map[string]bool{}
	for _, task := range tasks {
		if task.ID == jobID {
			continue
		}
		changes, seen := known[task.ID]
		if !seen {
			files, err := s.jobPromoteFiles(ctx, chat, &task)
			if err != nil {
				return nil, nil, err
			}
			changes = slices.ContainsFunc(files, func(file string) bool { return slices.Contains(paths, file) })
		}
		if open[task.ID] = changes; changes {
			rivals = append(rivals, task.ID)
		}
	}
	slices.Sort(rivals)
	return open, rivals, nil
}

// projectUnchanged reports, whenever it is asked, whether every project file
// the assessment read is as it was then.
func projectUnchanged(task *api.WorkerTask, assessment PromoteAssessment, roots []projectroot.RootRef) func() bool {
	promote := PromoteRootsForTask(task, roots)
	targets := make(map[string]previewTarget, len(assessment.primary))
	for path, at := range assessment.primary {
		identity, err := promote.locateIdentity(task, path)
		if err != nil {
			return func() bool { return false }
		}
		targets[identity.Primary] = observedTarget(at.content, at.exists, at.mode)
	}
	return func() bool {
		for file, then := range targets {
			content, exists, mode, err := readOptionalPromoteFile(file)
			if err != nil || observedTarget(content, exists, mode) != then {
				return false
			}
		}
		return true
	}
}

// forgetPreview drops the preview of a result that takes no landing.
func (s *MergeService) forgetPreview(sessionID, jobID string) {
	s.reviews.replace(jobID, nil)
	if s.Reconcile != nil {
		s.Reconcile.ClearPromotePathStatus(sessionID, jobID)
	}
}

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
	_, manifest, _, err := session.OpenTaskCheckpointStore(task, "")
	return manifest.CheckpointID, err
}
