package inputs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/people"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// SecretCaptureRequest carries one protected response to storage.
type SecretCaptureRequest struct {
	ProjectID, RootSessionID, SessionID, OperationID string
	Name, Variable, Purpose, Scope, Value            string
	// PersonID is the person who answered with the value.
	PersonID    string
	AgentUseTTL time.Duration
}

// SecretCaptureResult contains value-free storage metadata.
type SecretCaptureResult struct {
	Reference string
	Variable  string
	Discard   func(context.Context) error
}

// SecretCapture stores one protected response.
type SecretCapture func(ctx context.Context, req SecretCaptureRequest) (SecretCaptureResult, error)

// SecretVariableCheck validates an explicit secret variable name before prompting.
type SecretVariableCheck func(ctx context.Context, projectID, rootSessionID, scope, variable string) (reason, holder string, ok bool, err error)

// SetSecretCapture installs protected storage for secret answers.
func (m *Asks) SetSecretCapture(capture SecretCapture) {
	if m != nil {
		m.SecretCapture = capture
	}
}

// SetSecretVariableCheck installs pre-prompt variable availability checks.
func (m *Asks) SetSecretVariableCheck(check SecretVariableCheck) {
	if m != nil {
		m.SecretVariableCheck = check
	}
}

// ResolveUserSecret stores a pending response without persisting its raw value.
func (m *Asks) ResolveUserSecret(
	ctx context.Context,
	sessionID, runID, phaseID, value string,
) (*api.WorkflowRun, error) {
	if m == nil || m.SecretCapture == nil {
		return nil, fmt.Errorf("managed secret storage not configured")
	}
	if value == "" {
		return nil, runstate.ErrFeedbackEmptyResponse
	}
	answerer, err := people.Deciding(ctx)
	if err != nil {
		return nil, err
	}
	run, err := m.Runs.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	if err := runstate.VerifyExpectedRevision(ctx, run); err != nil {
		return nil, err
	}
	if run.SessionID != sessionID {
		return nil, runstate.ErrNotFound
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, runID)
	if err != nil {
		return nil, err
	}
	ask, ok := runstate.CoordinatorAskPendingFromVars(vars)
	if !ok || ask.ID != phaseID || ask.ResponseType != api.FeedbackResponseSecret || ask.Secret == nil {
		return nil, runstate.ErrFeedbackNotPending
	}
	if err := runstate.ValidateCoordinatorAskForResolution(run, ask, phaseID); err != nil {
		return nil, err
	}
	sess, err := m.SessionStore.Get(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	rootSessionID, err := sessiontree.RequireRoot(sess)
	if err != nil {
		return nil, err
	}
	result, err := m.SecretCapture(ctx, SecretCaptureRequest{
		ProjectID: sess.ProjectID, RootSessionID: rootSessionID, SessionID: sessionID,
		OperationID: "ask_user:" + ask.ID, Name: ask.Secret.Name, Variable: ask.Secret.Variable, Purpose: ask.Secret.Purpose,
		Scope: ask.Secret.Scope, Value: value, PersonID: answerer.ID,
		AgentUseTTL: time.Duration(ask.Secret.AgentUseTTLSeconds) * time.Second,
	})
	if err != nil {
		if result.Discard != nil {
			return nil, errors.Join(err, result.Discard(context.WithoutCancel(ctx)))
		}
		return nil, err
	}
	if result.Reference == "" {
		if result.Discard != nil {
			return nil, errors.Join(
				fmt.Errorf("managed secret storage returned an empty reference"),
				result.Discard(context.WithoutCancel(ctx)),
			)
		}
		return nil, fmt.Errorf("managed secret storage returned an empty reference")
	}

	var answered runstate.CoordinatorAsk
	stamped, err := m.Vars.Stamp(ctx, runID, func(ctx context.Context, current *api.WorkflowRun, currentVars map[string]any) (map[string]any, bool, error) {
		if err := runstate.VerifyExpectedRevision(ctx, current); err != nil {
			return nil, false, err
		}
		if current.CurrentPhase != run.CurrentPhase {
			return nil, false, fmt.Errorf("%w: %q", runstate.ErrFeedbackNotPending, phaseID)
		}
		pending, ok := runstate.CoordinatorAskPendingFromVars(currentVars)
		if !ok || pending.ID != phaseID || pending.ResponseType != api.FeedbackResponseSecret {
			return nil, false, runstate.ErrFeedbackNotPending
		}
		if err := runstate.ValidateCoordinatorAskForResolution(current, pending, phaseID); err != nil {
			return nil, false, err
		}
		now := time.Now().UTC()
		pending.State = runstate.CoordinatorAskAnswered
		pending.AnswerType = api.FeedbackResponseSecret
		pending.Response = result.Reference
		pending.SecretVariable = result.Variable
		pending.ResolvedBy, pending.ResolvedByPersonID = "user", answerer.ID
		pending.AnsweredAt = &now
		currentVars = runstate.SetFeedbackResponse(currentVars, phaseID, result.Reference)
		currentVars = runstate.SetCoordinatorAsk(currentVars, pending)
		currentVars = runstate.StampHitlConsulted(currentVars, current.CurrentPhase)
		answered = pending
		return currentVars, true, nil
	})
	if err != nil {
		if result.Discard != nil {
			return nil, errors.Join(err, result.Discard(context.WithoutCancel(ctx)))
		}
		return nil, err
	}
	if stamped == nil {
		if result.Discard != nil {
			return nil, errors.Join(runstate.ErrNotFound, result.Discard(context.WithoutCancel(ctx)))
		}
		return nil, runstate.ErrNotFound
	}
	m.Cards.answered.add(sessionID, answered)
	m.Cards.StampFeedbackAnswer(ctx, sessionID, runID, phaseID, runstate.AnnouncementMessageID(runID, phaseID), result.Reference, answerer.ID)
	return m.Feedback.advanceAfterFeedback(ctx, stamped, phaseID, result.Reference)
}
