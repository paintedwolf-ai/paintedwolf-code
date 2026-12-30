package inputs

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/promptresult"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/publication"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// AcceptsEmptyRequest reports whether an empty submit has defined workflow semantics.
func (m *Requests) AcceptsEmptyRequest(ctx context.Context, sessionID string) bool {
	if m == nil {
		return false
	}
	sess, err := m.SessionStore.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return false
	}
	run, vars, err := m.Runs.ActiveStateBySession(ctx, sessionID)
	if err != nil || (sess.Mode == api.SessionModeAsk && (run == nil || runstate.IsAmbientRun(run))) {
		return false
	}
	if run == nil {
		return m.acceptsEmptyAmbientRequest(ctx, sessionID)
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil || manifest.Request == nil || runstate.RequestPending(vars) {
		return false
	}
	return acceptsEmptySubmit(manifest.Request, vars)
}

// Empty-submit preflight resolves the default without creating a run.
func (m *Requests) acceptsEmptyAmbientRequest(ctx context.Context, sessionID string) bool {
	sess, err := m.SessionStore.Get(ctx, sessionID)
	if err != nil || sess == nil || sess.IsWorkerChild() {
		return false
	}
	ref, err := workflowdef.LoadRegistryConfig(extpacks.Bundled(config.PlatformFlows))
	if err != nil {
		return false
	}
	manifest, err := m.Resolver.ForSession(ctx, sess.WorkspacePath, sessionID, ref.ID, ref.Version)
	return err == nil && manifest.Request != nil && acceptsEmptySubmit(manifest.Request, nil)
}

// acceptsEmptySubmit reports whether this turn may resolve the request with no text.
func acceptsEmptySubmit(request *workflowdef.ManifestRequest, vars map[string]any) bool {
	state, _ := runstate.RequestStateFromVars(vars)
	return request.Cadence == workflowdef.RequestCadenceEachTurn || state == nil || state.Status == runstate.RequestStatusWaiting
}

// PrepareUserRequest resolves an active request before model execution.
func (m *Requests) PrepareUserRequest(ctx context.Context, sessionID, text string) (string, *promptresult.Result, bool, error) {
	text = strings.TrimSpace(text)
	if m == nil {
		return text, nil, false, nil
	}
	if run, err := m.Ambient.EnsureSessionWorkflow(ctx, sessionID); err != nil || run == nil {
		return text, nil, false, err
	}
	run, vars, err := m.Runs.ActiveStateBySession(ctx, sessionID)
	if err != nil || run == nil {
		return text, nil, false, err
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil || manifest.Request == nil {
		return text, nil, false, err
	}
	if runstate.RequestPending(vars) {
		return text, nil, false, nil
	}
	if !acceptsEmptySubmit(manifest.Request, vars) {
		return text, nil, false, nil
	}
	if text != "" {
		_, err = m.stampResolvedRequest(ctx, run.ID, manifest.Request, text, "explicit")
		return text, nil, false, err
	}
	if fallback := strings.TrimSpace(manifest.Request.Default); fallback != "" {
		_, err = m.stampResolvedRequest(ctx, run.ID, manifest.Request, fallback, "default")
		return fallback, nil, false, err
	}
	var card *api.Message
	stamped, err := m.Vars.Stamp(ctx, run.ID, func(_ context.Context, current *api.WorkflowRun, currentVars map[string]any) (map[string]any, bool, error) {
		currentState, _ := runstate.RequestStateFromVars(currentVars)
		sequence := 1
		if currentState != nil {
			sequence = currentState.Sequence + 1
		}
		currentVars = runstate.SetRequestState(currentVars, manifest.Request, runstate.RequestStatusPending, "", "", sequence, true)
		currentVars = runstate.SetFeedbackPending(currentVars, runstate.WorkflowRequestFeedbackID, manifest.Request.Question)
		currentVars, card = runstate.StampPendingAnnouncement(current, currentVars)
		return currentVars, true, nil
	})
	if err != nil {
		return "", nil, false, err
	}
	m.Cards.AppendAnnouncement(ctx, sessionID, card)
	m.Feedback.NotifyPending(ctx, sessionID, map[string]any{"user_feedback": map[string]any{
		runstate.WorkflowRequestFeedbackID: map[string]any{"pending": true},
	}})
	messageID := run.ID
	if card != nil {
		messageID = card.ID
	}
	if stamped != nil {
		m.Publication.PublishSession(ctx, stamped)
	}
	return "", &promptresult.Result{
		MessageID: messageID,
	}, true, nil
}

func (m *Requests) stampResolvedRequest(ctx context.Context, runID string, request *workflowdef.ManifestRequest, text, source string) (*api.WorkflowRun, error) {
	return m.Vars.Stamp(ctx, runID, func(ctx context.Context, run *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		state, _ := runstate.RequestStateFromVars(vars)
		sequence := 1
		if state != nil {
			sequence = state.Sequence + 1
		}
		storedText := m.ScreenRequest(ctx, run.SessionID, strings.TrimSpace(text))
		return runstate.SetRequestState(vars, request, runstate.RequestStatusResolved, storedText, source, sequence, true), true, nil
	})
}

func (m *Requests) MarkRequestPhaseActive(ctx context.Context, runID string) (*api.WorkflowRun, int64, error) {
	var committedEntryID int64
	updated, err := m.Vars.Stamp(ctx, runID, func(ctx context.Context, run *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		state, ok := runstate.RequestStateFromVars(vars)
		if !ok || runstate.RequestPhaseActive(vars) {
			committedEntryID = runstate.PhaseWakeFromVars(vars, run).EntryID
			return vars, false, nil
		}
		request := &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadence(state.Cadence)}
		storedText := m.ScreenRequest(ctx, run.SessionID, state.Text)
		vars = runstate.SetRequestState(vars, request, state.Status, storedText, state.Source, state.Sequence, true)
		if existing, hasExisting := runstate.CommittedPhaseWakeFromVars(vars, run); hasExisting {
			// Preserve the committed initial entry or any intervening advance's entry.
			committedEntryID = existing.EntryID
		} else {
			committedEntryID = run.Revision + 1
			vars = runstate.StampPhaseWake(vars, runstate.PhaseWakeRecord{
				EntryID:  committedEntryID,
				Kind:     runstate.PhaseWakeEntry,
				Phase:    run.CurrentPhase,
				WakeOwed: true,
			})
		}
		return vars, true, nil
	})
	return updated, committedEntryID, err
}

func (m *Requests) activateResolvedRequestPhase(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, sess *api.Session) (*api.WorkflowRun, error) {
	if m.Settlement == nil {
		activated, err := m.Phases.ActivateInitial(ctx, run, manifest, sess.WorkspacePath, true, nil)
		if err != nil {
			return nil, err
		}
		updated, _, err := m.MarkRequestPhaseActive(ctx, activated.ID)
		return updated, err
	}
	activated, err := m.Phases.ActivateInitial(ctx, run, manifest, sess.WorkspacePath, false, nil)
	if err != nil {
		return nil, err
	}
	var entryID int64
	activated, entryID, err = m.MarkRequestPhaseActive(ctx, activated.ID)
	if err != nil {
		return nil, err
	}
	switch activated.Status {
	case api.WorkflowRunStatusRunning:
		if err := m.Settlement.WakePhase(ctx, activated, entryID); err != nil {
			return activated, err
		}
	case api.WorkflowRunStatusPausedOnChild:
		reconciled, err := m.Settlement.ReconcileRun(ctx, activated.ID)
		if err != nil {
			return activated, err
		}
		if reconciled != nil {
			activated = reconciled
		}
	case api.WorkflowRunStatusPaused,
		api.WorkflowRunStatusComplete,
		api.WorkflowRunStatusFailed,
		api.WorkflowRunStatusCanceled,
		api.WorkflowRunStatusInterrupted:
	default:
		return activated, fmt.Errorf("unexpected workflow run status %q", activated.Status)
	}
	return activated, nil
}

func (m *Requests) ResumeResolvedRequestPhase(ctx context.Context, run *api.WorkflowRun) (bool, error) {
	if m == nil || run == nil {
		return false, nil
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return false, err
	}
	if runstate.PhaseEntryStatus(vars) != runstate.PhaseEntryNeedsInitialActivation {
		return false, nil
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return false, err
	}
	sess, err := m.SessionStore.Get(ctx, run.SessionID)
	if err != nil {
		return false, err
	}
	activated, err := m.activateResolvedRequestPhase(ctx, run, manifest, sess)
	if err != nil {
		return false, err
	}
	m.Publication.Publish(ctx, sess, activated)
	return true, nil
}

// NotifyAccepted runs only after a request has been committed.
func (m *Requests) NotifyAccepted(ctx context.Context, sessionID, text string) {
	if m.OnRequestAccepted != nil && strings.TrimSpace(text) != "" {
		m.OnRequestAccepted(ctx, sessionID, text)
	}
}

// ScreenRequest prepares the durable copy of workflow request text.
func (m *Requests) ScreenRequest(ctx context.Context, sessionID, text string) string {
	if m.RequestTextScreen == nil {
		return text
	}
	return m.RequestTextScreen(ctx, sessionID, text)
}

type Requests struct {
	Approvals         RequestApprovals
	Runs              runstate.RunsRepository
	SessionStore      Sessions
	TranscriptStore   Transcript
	Resolver          *workflowcatalog.Resolver
	Vars              *runstate.Variables
	Ambient           Ambient
	Phases            RequestPhases
	Settlement        RequestSettlement
	Publication       *publication.Runs
	Feedback          *Feedback
	Cards             *Cards
	OnRequestAccepted func(context.Context, string, string)
	RequestTextScreen func(context.Context, string, string) string
}

func (m *Requests) ResolveWorkflowRequest(ctx context.Context, answererID, sessionID string, run *api.WorkflowRun, manifest workflowdef.Manifest, response string) (*api.WorkflowRun, error) {
	storedResponse := m.ScreenRequest(ctx, sessionID, response)
	phaseWasActive := false
	beforeVars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	expectedSeq := 0
	if beforeState, ok := runstate.RequestStateFromVars(beforeVars); ok && beforeState.Sequence > 0 {
		expectedSeq = beforeState.Sequence
	}
	target := answerTarget{phase: run.CurrentPhase, key: runstate.WorkflowRequestFeedbackID}
	var messageID string
	var card *api.Message
	var resolvedVars map[string]any
	stamped, err := m.Vars.Stamp(ctx, run.ID, func(ctx context.Context, current *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		card = nil
		resolvedVars = nil
		if err := target.check(ctx, current, vars); err != nil {
			return nil, false, err
		}
		if current.Revision != run.Revision {
			return nil, false, fmt.Errorf("%w: workflow run %s changed from revision %d to %d", runstate.ErrRevisionConflict, current.ID, run.Revision, current.Revision)
		}
		if !runstate.RequestPending(vars) {
			return nil, false, runstate.ErrFeedbackNotPending
		}
		messageID = runstate.FeedbackMessageID(vars, target.key)
		state, _ := runstate.RequestStateFromVars(vars)
		if expectedSeq > 0 && (state == nil || state.Sequence != expectedSeq) {
			return nil, false, runstate.ErrFeedbackNotPending
		}
		sequence := 1
		if state != nil && state.Sequence > 0 {
			sequence = state.Sequence
		}
		phaseWasActive = runstate.RequestPhaseActive(vars)
		vars = runstate.SetFeedbackResponse(vars, runstate.WorkflowRequestFeedbackID, storedResponse)
		vars = runstate.SetRequestState(vars, manifest.Request, runstate.RequestStatusResolved, storedResponse, "answer", sequence, phaseWasActive)
		if !phaseWasActive {
			var err error
			sess, err := m.SessionStore.Get(ctx, sessionID)
			if err != nil {
				return nil, false, err
			}
			vars, err = m.Phases.InitializeVars(ctx, sess, current, manifest, vars)
			if err != nil {
				return nil, false, err
			}
			if def, ok := manifest.PhaseByID(current.CurrentPhase); ok {
				vars, err = m.Approvals.AutoApproveOnPhase(ctx, current, manifest, def, vars)
				if err != nil {
					return nil, false, err
				}
			}
			vars, card = runstate.StampPendingAnnouncement(current, vars)
			wakeOwed := true
			if def, ok := manifest.PhaseByID(current.CurrentPhase); ok && def.InvokeWorkflow != nil &&
				(def.InvokeTrigger == "" || def.InvokeTrigger == workflowdef.InvokeTriggerPhaseEnter) {
				wakeOwed = false
			}
			vars = runstate.StampPhaseWake(vars, runstate.PhaseWakeRecord{
				EntryID:  current.Revision + 1,
				Kind:     runstate.PhaseWakeEntry,
				Phase:    current.CurrentPhase,
				WakeOwed: wakeOwed,
			})
		}
		resolvedVars = vars
		return vars, true, nil
	})
	if err != nil {
		return nil, err
	}
	m.NotifyAccepted(ctx, sessionID, response)
	m.Cards.StampFeedbackAnswer(ctx, sessionID, run.ID, runstate.WorkflowRequestFeedbackID, messageID, response, answererID)
	m.Feedback.NotifyResolved(ctx, sessionID, run.ID, runstate.WorkflowRequestFeedbackID, response)
	m.Cards.AppendAnnouncement(ctx, sessionID, card)
	m.Feedback.NotifyPending(ctx, sessionID, resolvedVars)
	if phaseWasActive {
		m.Feedback.wakeResolved(ctx, stamped)
		m.Publication.PublishSession(ctx, stamped)
		return stamped, nil
	}
	sess, err := m.SessionStore.Get(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	activated, err := m.activateResolvedRequestPhase(ctx, stamped, manifest, sess)
	if err != nil {
		return nil, err
	}
	m.Publication.Publish(ctx, sess, activated)
	return activated, nil
}
