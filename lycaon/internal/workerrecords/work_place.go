package workerrecords

import (
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// WorkPlace describes where a worker job works.
// Additional fields (such as a resolved folder address for
// WorkerWorkspaceKindOwnFolder) attach to this struct without changing callers.
type WorkPlace struct {
	Kind api.WorkerWorkspaceKind
}

// JobWorkPlaceInput carries the stored job, its round, and its latest
// preparation for determining where the job works.
type JobWorkPlaceInput struct {
	Task        *api.WorkerTask
	Round       *Round
	Preparation *Preparation
	// Unreadable marks that the job, round, or preparation could not be read
	// cleanly.
	Unreadable bool
}

// JobWorkPlace is the single host answer to where a job works, derived from
// the stored job, its round, and its preparation. An unreadable input always
// returns api.WorkerWorkspaceKindUnreadable, never api.WorkerWorkspaceKindProject.
func JobWorkPlace(in JobWorkPlaceInput) WorkPlace {
	if in.Unreadable || in.Task == nil || in.Task.WorkspaceKind == api.WorkerWorkspaceKindUnreadable {
		return WorkPlace{Kind: api.WorkerWorkspaceKindUnreadable}
	}
	if in.Round != nil {
		_, review, err := in.Round.Subject()
		if err != nil {
			return WorkPlace{Kind: api.WorkerWorkspaceKindUnreadable}
		}
		if review {
			return WorkPlace{Kind: api.WorkerWorkspaceKindReviewedState}
		}
	}
	if strings.TrimSpace(in.Task.ReviewOf) != "" {
		return WorkPlace{Kind: api.WorkerWorkspaceKindReviewedState}
	}
	if in.Task.EffectiveScope().IsWrite() ||
		in.Task.IsolatedWorkspace ||
		strings.TrimSpace(in.Task.WorkspaceRoot) != "" ||
		strings.TrimSpace(in.Task.WorkspaceOverlayPath) != "" ||
		(in.Preparation != nil && strings.TrimSpace(in.Preparation.PreparationRef) != "") {
		return WorkPlace{Kind: api.WorkerWorkspaceKindOwnFolder}
	}
	return WorkPlace{Kind: api.WorkerWorkspaceKindProject}
}
