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
	return m.progressPrerequisitesOf(ctx, sess), ctx.Err()
}

func (m *Service) progressPrerequisitesOf(ctx context.Context, sess *api.Session) progress.PrerequisiteState {
	root := sessiontree.Root(sess)
	var snapshot progress.Snapshot
	var unread []error
	if m.progress != nil {
		var err error
		snapshot, err = m.progress.Snapshot(ctx, root)
		unread = append(unread, err)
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
		state.ReviewLoopActive, unread = active, append(unread, err)
	}
	if m.ProgressClosure != nil {
		waiting, err := m.ProgressClosure.Shown(ctx, root)
		state.Reconciliation, unread = waiting, append(unread, err)
	}
	state.Unread = errors.Join(unread...)
	return state
}
