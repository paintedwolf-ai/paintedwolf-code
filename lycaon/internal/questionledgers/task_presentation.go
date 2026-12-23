package questionledgers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/timelayout"
)

// PresentationTxDB provides transactional access to presentation_arbitrations.
type PresentationTxDB interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// TaskPresentationKind names a host-managed task presentation occurrence class.
type TaskPresentationKind string

const (
	TaskPresentationScanDone       TaskPresentationKind = "scan_done"
	TaskPresentationWorkerTerminal TaskPresentationKind = "worker_terminal"
	TaskPresentationWorkerLeg      TaskPresentationKind = "worker_leg"
)

// TaskOccurrence constructs the canonical OccurrenceIdentity and host claimant
// ID for a task-backed presentation occurrence.
func TaskOccurrence(kind TaskPresentationKind, id string) (OccurrenceIdentity, string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return OccurrenceIdentity{}, "", fmt.Errorf("task presentation %s requires non-empty id", kind)
	}
	var claimantPrefix string
	switch kind {
	case TaskPresentationScanDone:
		claimantPrefix = "scan_wait:"
	case TaskPresentationWorkerTerminal:
		claimantPrefix = "worker_outcome:"
	case TaskPresentationWorkerLeg:
		claimantPrefix = "worker_leg_outcome:"
	default:
		return OccurrenceIdentity{}, "", fmt.Errorf("unknown task presentation kind %q", kind)
	}
	return OccurrenceIdentity{Kind: "task", TaskID: string(kind) + ":" + id}, claimantPrefix + id, nil
}

// WorkerCompletionID names one completion of a worker job. A job that stops
// for a decision and is resumed completes again under the same job ID, and each
// completion is presented on its own.
func WorkerCompletionID(jobID string, completedAt *time.Time) string {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" || completedAt == nil {
		return jobID
	}
	return jobID + "@" + timelayout.Format(completedAt.UTC())
}

// WorkerCompletionJob returns the job a WorkerCompletionID names.
func WorkerCompletionJob(completionID string) string {
	if at := strings.LastIndex(completionID, "@"); at >= 0 {
		return completionID[:at]
	}
	return completionID
}

// TaskID returns the task an occurrence of this kind presents.
func (kind TaskPresentationKind) TaskID(id string) string {
	if kind == TaskPresentationScanDone {
		return id
	}
	return WorkerCompletionJob(id)
}

// ParseTaskOccurrenceKey decodes a persisted task occurrence key
// ("task:<kind>:<id>") into its typed kind, object ID, and OccurrenceIdentity.
func ParseTaskOccurrenceKey(occurrenceKey string) (TaskPresentationKind, string, OccurrenceIdentity, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(occurrenceKey), "task:")
	if !ok {
		return "", "", OccurrenceIdentity{}, false
	}
	rawKind, id, ok := strings.Cut(rest, ":")
	if !ok {
		return "", "", OccurrenceIdentity{}, false
	}
	kind := TaskPresentationKind(strings.TrimSpace(rawKind))
	id = strings.TrimSpace(id)
	switch kind {
	case TaskPresentationScanDone, TaskPresentationWorkerTerminal, TaskPresentationWorkerLeg:
		if id == "" {
			return kind, "", OccurrenceIdentity{}, false
		}
		return kind, id, OccurrenceIdentity{Kind: "task", TaskID: string(kind) + ":" + id}, true
	default:
		return "", "", OccurrenceIdentity{}, false
	}
}

// ReservedClaim carries the fenced arbitration identity returned by
// ReservePresentation so callers propagate the exact reserved owner and
// generation through admission and acknowledgment.
type ReservedClaim struct {
	ArbitrationID   string
	OccurrenceKey   string
	ClaimantKind    ClaimantKind
	ClaimantID      string
	ClaimGeneration int64
}

// ReservePresentation executes one transactional ArbitratePresentation call and
// returns the fenced ReservedClaim when granted.
func ReservePresentation(
	ctx context.Context,
	db PresentationTxDB,
	occ OccurrenceIdentity,
	destinationSessionID string,
	claimant Claimant,
) (ReservedClaim, bool, error) {
	if db == nil {
		return ReservedClaim{}, false, errors.New("presentation arbiter unavailable")
	}
	occKey, err := occ.Key()
	if err != nil {
		return ReservedClaim{}, false, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return ReservedClaim{}, false, fmt.Errorf("begin presentation arbitration tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := ArbitratePresentation(ctx, tx, occ, destinationSessionID, claimant)
	if err != nil {
		return ReservedClaim{}, false, fmt.Errorf("arbitrate presentation: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return ReservedClaim{}, false, fmt.Errorf("commit presentation arbitration: %w", err)
	}
	if !res.Granted {
		return ReservedClaim{}, false, nil
	}
	owner := res.Owner()
	return ReservedClaim{
		ArbitrationID:   res.ArbitrationID,
		OccurrenceKey:   occKey,
		ClaimantKind:    owner.Kind,
		ClaimantID:      owner.ID,
		ClaimGeneration: owner.Generation,
	}, true, nil
}
