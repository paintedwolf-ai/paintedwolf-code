package workerops

import (
	"context"
	"errors"
	"os"

	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// PendingApprovals lists the checkpoints pending in a session.
type PendingApprovals interface {
	ListPending(ctx context.Context, sessionID string, kind *api.CheckpointKind) ([]api.CheckpointEvent, error)
}

// NewReader reads workers with every fact their state derives from: records,
// jobs, decisions, lane recovery, landings and tool approvals pending in the child.
// approvals may be nil when no checkpoint store is configured.
func NewReader(records *workerrecords.Store, jobs Jobs, decisions Decisions, landings Landings, approvals PendingApprovals) Reader {
	lanes := workerlane.NewM14State(jobs)
	toolApproval := api.CheckpointKindToolApproval
	return Reader{
		Records:   records,
		Jobs:      jobs,
		Decisions: decisions,
		Readiness: func(ctx context.Context, actor workerrecords.Actor, workerID string) (workerstate.RecoveryCause, error) {
			prep, ok, err := records.LatestPreparation(ctx, actor, workerID)
			if err != nil || !ok {
				return workerstate.NoRecovery, err
			}
			snap, ok := workspace.BranchWorkspaceState(prep.PreparationRef)
			if !ok {
				if _, statErr := os.Lstat(prep.PreparationRef); statErr == nil || !errors.Is(statErr, os.ErrNotExist) {
					return workerstate.RecordUnavailable, nil
				}
			} else if snap.Readiness == claim.StateRecoveryRequired || snap.Readiness == claim.StateFailedPreparation {
				return workerstate.RecoveryNeeded, nil
			}
			round, _, hasResult, err := records.LatestSettledResult(ctx, actor, workerID)
			if err != nil || !hasResult {
				return workerstate.NoRecovery, err
			}
			unsettled, err := lanes.PromotionUnsettled(ctx, round.JobID)
			if unsettled {
				return workerstate.RecoveryNeeded, err
			}
			return workerstate.NoRecovery, err
		},
		Landings: landings,
		ApprovalWait: func(ctx context.Context, childSessionID string) (bool, error) {
			if approvals == nil {
				return false, nil
			}
			pending, err := approvals.ListPending(ctx, childSessionID, &toolApproval)
			return len(pending) > 0, err
		},
	}
}
