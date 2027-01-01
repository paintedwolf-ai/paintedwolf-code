package turnguards

import (
	"context"
	"errors"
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
	state, err := m.progressPrerequisitesOf(ctx, sess)
	return state, errors.Join(err, ctx.Err())
}

func (m *Service) progressPrerequisitesOf(ctx context.Context, sess *api.Session) (progress.PrerequisiteState, error) {
	root := sessiontree.Root(sess)
	var snapshot progress.Snapshot
	if m.progress != nil {
		snapshot, _ = m.progress.Snapshot(ctx, root)
	}
	state := progress.PrerequisiteState{
		SessionID:     sess.ID,
		RootSessionID: root,
		Missing:       snapshot.Missing(),
		OpenSteps:     snapshot.OpenStepCount(),
		WorkerChild:   sess.IsWorkerChild(),
	}
	if m.workflows != nil && m.workflows.Policy != nil {
		active, err := m.workflows.Policy.ActivePhaseHasReviewLoop(ctx, sess.ID)
		if err != nil {
			return progress.PrerequisiteState{}, err
		}
		state.ReviewLoopActive = active
	}
	if m.ProgressClosure != nil {
		waiting, err := m.ProgressClosure.Shown(ctx, root)
		if err != nil {
			return progress.PrerequisiteState{}, err
		}
		state.Reconciliation = waiting
	}
	return state, nil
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
