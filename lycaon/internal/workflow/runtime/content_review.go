package runtime

import (
	"cmp"
	"context"
	"fmt"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// ContentReview returns the review in force for a session's changes and the
// name of the workflow that asks for it. A called workflow that states none
// leaves its caller's in force. Nil means no workflow states one.
func (m *SessionPolicy) ContentReview(ctx context.Context, sessionID string) (string, *workflowdef.PhaseContentReview, error) {
	run, err := m.governingRun(ctx, sessionID)
	for err == nil && run != nil {
		manifest, manifestErr := m.Resolver.ForRun(ctx, run)
		if manifestErr != nil {
			return "", nil, runstate.Unread("workflow of run", manifestErr)
		}
		phase, phaseErr := manifest.CurrentPhase(run)
		if phaseErr != nil {
			return "", nil, runstate.Unread("phase of run", phaseErr)
		}
		if review := manifest.ContentReview(phase); review != nil {
			return cmp.Or(manifest.Name, manifest.ID), review, nil
		}
		if !workflowdef.RunHasParent(run) {
			return "", nil, nil
		}
		callerID := *run.ParentRunID
		run, err = m.Runs.Get(ctx, callerID)
		if err == nil && run == nil {
			err = fmt.Errorf("calling workflow run %s: %w", callerID, runstate.ErrNoActiveRun)
		}
		err = runstate.Unread("calling workflow run", err)
	}
	return "", nil, err
}

// governingRun is the active run of the chat a session works for. A worker has
// a session of its own and no run in it.
func (m *SessionPolicy) governingRun(ctx context.Context, sessionID string) (*api.WorkflowRun, error) {
	for {
		run, err := m.activeRunForPolicy(ctx, sessionID)
		if err != nil || run != nil {
			return run, err
		}
		sess, err := m.Sessions.Get(ctx, sessionID)
		if err != nil {
			return nil, runstate.Unread("session of workflow", err)
		}
		if !sess.IsWorkerChild() {
			return nil, nil
		}
		sessionID = sess.ParentSessionID
	}
}
