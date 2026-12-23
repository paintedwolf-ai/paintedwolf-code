package worker

import (
	"crypto/sha256"
	"io/fs"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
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

// recordPreview keeps what a preview of a result found, with the project files
// it found it against.
func (s *MergeService) recordPreview(sessionID string, task *api.WorkerTask, out *api.WorkerMergeResult, assessment PromoteAssessment, roots []projectroot.RootRef) {
	if s.Reconcile == nil {
		return
	}
	if rows := promotionstate.NormalizePromotePathStatusRows(out.PathStatus); len(rows) > 0 {
		s.Reconcile.RecordPromotePathStatus(sessionID, task.ID, rows)
	}
	order, after, before, _ := aggregateOverlayPromoteOrder(assessment.PathOrders)
	found := overlayplan.PreviewSnapshot{
		ID: "preview-" + uuid.NewString(), PromoteOrder: order, PromoteAfter: after, BlockedBy: before, CleanPaths: assessment.CleanPaths,
	}
	for _, c := range assessment.Conflicts {
		found.ConflictPaths = append(found.ConflictPaths, c.Path)
	}
	s.Reconcile.RecordPreview(sessionID, task.ID, found, projectUnchanged(task, assessment, roots))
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
