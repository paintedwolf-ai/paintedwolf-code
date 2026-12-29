package turnguards

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/progress"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/pkg/api"
)

// ProgramProgressState supplies current progress and workflow facts to reached operations.
func (m *Service) ProgramProgressState(ctx context.Context, sessionID string) (progress.PrerequisiteState, error) {
	if err := ctx.Err(); err != nil {
		return progress.PrerequisiteState{}, err
	}
	if m == nil || m.store == nil {
		return progress.PrerequisiteState{}, fmt.Errorf("session progress facts unavailable")
	}
	sess, err := m.store.Get(ctx, sessionID)
	if err != nil {
		return progress.PrerequisiteState{}, err
	}
	if sess == nil || sess.ID != sessionID {
		return progress.PrerequisiteState{}, fmt.Errorf("session progress identity unavailable")
	}
	state, _, err := m.progressPrerequisitesWithSnapshot(ctx, sess)
	if err != nil {
		return progress.PrerequisiteState{}, err
	}
	return state, ctx.Err()
}

func (m *Service) progressPrerequisitesWithSnapshot(ctx context.Context, sess *api.Session) (progress.PrerequisiteState, progress.Snapshot, error) {
	root := sessiontree.RootID(ctx, m.store, sess.ID)
	var snapshot progress.Snapshot
	if m.progress != nil {
		var err error
		snapshot, err = m.progress.Snapshot(ctx, root)
		if err != nil {
			return progress.PrerequisiteState{}, progress.Snapshot{}, err
		}
	}
	state := progress.PrerequisiteState{
		SessionID:        sess.ID,
		RootSessionID:    root,
		Missing:          snapshot.Missing(),
		OpenSteps:        snapshot.OpenStepCount(),
		WorkerChild:      sess.IsWorkerChild(),
		ReviewLoopActive: m.workflows != nil && m.workflows.Policy != nil && m.workflows.Policy.ActivePhaseHasReviewLoop(ctx, sess.ID),
	}
	if m.ProgressClosure != nil && !sess.IsWorkerChild() {
		rec, err := m.ProgressClosure.PresentedReconciliation(ctx, root)
		if err != nil {
			return progress.PrerequisiteState{}, progress.Snapshot{}, err
		}
		if snapshot.OpenStepCount() > 0 {
			state.Reconciliation = rec
		}
	}
	return state, snapshot, nil
}

// ProgramProgressStore exposes the session progress store for command-envelope
// progress_update application.
func (m *Service) ProgramProgressStore() progress.Store {
	if m == nil {
		return nil
	}
	store, _ := m.progress.(progress.Store)
	return store
}

// ProgramProgressReconciler exposes the coordinator progress reconciler for
// command-envelope progress_update application.
func (m *Service) ProgramProgressReconciler() progress.TxReconciler {
	if m == nil || m.ProgressClosure == nil {
		return nil
	}
	return m.ProgressClosure
}
