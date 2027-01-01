package assembly

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"

	"github.com/lycaon/lycaon/pkg/api"
)

// siblingNoteInjectCap bounds how many fresh peer notes ride one worker turn.
const siblingNoteInjectCap = 8

// WorkerContextBuilder loads leg metadata for child session prompts.
type WorkerContextBuilder interface {
	BuildWorkerPromptContext(ctx context.Context, childSessionID string, sess *api.Session) (inject.WorkerLegContext, error)
}

// SiblingNoteDeliveryRecorder prepares retained context and commits it after a response.
type SiblingNoteDeliveryRecorder interface {
	PrepareSiblingNotes(context.Context, string, int) (inject.SiblingNotePage, error)
	CommitSiblingNotes(context.Context, string, string, int64, []inject.SiblingNote) error
}

// PeerReservationSource returns the paths sibling workers hold in folders that
// this worker works in, and whether other workers of its chat are still open.
type PeerReservationSource interface {
	PeerReservations(ctx context.Context, childSessionID string) ([]inject.ReservedPath, error)
	OtherWorkers(ctx context.Context, childSessionID string) (inject.OtherWorkers, error)
}

// FilterChecklistDedup drops L3 checklist lines that duplicate the persona's process steps.
func FilterChecklistDedup(checklist, processBullets []string) []string {
	if len(checklist) == 0 || len(processBullets) == 0 {
		return checklist
	}
	out := make([]string, 0, len(checklist))
	for _, item := range checklist {
		itemNorm := strings.ToLower(strings.TrimSpace(item))
		dup := false
		for _, proc := range processBullets {
			if itemNorm != "" && itemNorm == strings.ToLower(strings.TrimSpace(proc)) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		out = append(out, item)
	}
	return out
}
