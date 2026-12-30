package workerops

import (
	"context"

	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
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
			recovery, err := lanes.Readiness(ctx, prep.PreparationRef)
			if err != nil {
				return workerstate.NoRecovery, err
			}
			if recovery {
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
