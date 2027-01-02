package workercompletion

import (
	"errors"

	"github.com/lycaon/lycaon/pkg/api"
)

// ErrNoSettledObservation marks a finished round with no usable inspection.
// Its folder may already have been assigned to a different round.
var ErrNoSettledObservation = errors.New("settled workspace observation unavailable")

// ChangesUnread reports whether report is of a round whose changes could not all be
// read. Such a report is dirty and has no summary. Any paths it names did change,
// but others may have too.
func ChangesUnread(report *api.WorkerChangeReport) bool {
	return report != nil && report.WorkspaceDirty && report.Changed == nil
}

// WorkspaceChangeObservation is the host inspection of a worker-owned baseline.
// Reported file names and primary-workspace dirt are not baseline observations.
type WorkspaceChangeObservation struct {
	Paths []string
	Err   error
}
