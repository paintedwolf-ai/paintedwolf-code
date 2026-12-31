package inputs

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/lifecycle"
	"github.com/lycaon/lycaon/internal/workflow/publication"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Feedback) TryResolveUserFeedback(ctx context.Context, sessionID, messageID, authorPersonID, message string) error {
	if m == nil || strings.TrimSpace(message) == "" {
		return nil
	}
	authorPersonID = strings.TrimSpace(authorPersonID)
	if authorPersonID == "" {
		return fmt.Errorf("feedback reply %q has no author", messageID)
	}
	active, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil || active == nil {
		return err
	}
	if id := strings.TrimSpace(messageID); id != "" && id == strings.TrimSpace(active.StartMessageID) {
		return nil
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, active.ID)
	if err != nil {
		return err
	}
	// Coordinator asks resolve only through typed endpoints.
	if _, ok := runstate.CoordinatorAskPendingFromVars(vars); ok {
		return nil
	}
	if phaseID, ok := runstate.PendingFeedbackPhase(vars); ok {
		_, err = m.resolveUserFeedback(ctx, authorPersonID, sessionID, active.ID, phaseID, strings.TrimSpace(message))
		return err
	}
	key, _, ok := runstate.PendingDecisionPhase(vars)
	if !ok {
		return nil
	}
	manifest, err := m.Resolver.ForRun(ctx, active)
	if err != nil {
		return err
	}
	def, err := manifest.CurrentPhase(active)
	if err != nil {
		return err
	}
	if !runstate.IntakeContainsKey(def, key) {
		return nil
	}
	_, err = m.resolveUserFeedback(ctx, authorPersonID, sessionID, active.ID, active.CurrentPhase, strings.TrimSpace(message))
	return err
}
func (m *Feedback) ResolveUserFeedback(ctx context.Context, sessionID, runID, phaseID, response string) (*api.WorkflowRun, error) {
	if m == nil {
		return nil, fmt.Errorf("workflow manager not configured")
	}
	answerer, err := people.Deciding(ctx)
	if err != nil {
		return nil, err
	}
	return m.resolveUserFeedback(ctx, answerer.ID, sessionID, runID, phaseID, response)
}
func (m *Feedback) resolveUserFeedback(ctx context.Context, answererID, sessionID, runID, phaseID, response string) (*api.WorkflowRun, error) {
	response = strings.TrimSpace(response)
	if response == "" {
		return nil, runstate.ErrFeedbackEmptyResponse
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
	if run.Status != api.WorkflowRunStatusRunning {
		if run.Status.IsTerminal() {
			return nil, fmt.Errorf("%w: %q", runstate.ErrFeedbackNotPending, phaseID)
		}
		return nil, fmt.Errorf("%w: run %s is not running", runstate.ErrRevisionConflict, run.ID)
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return nil, err
	}
	if phaseID == runstate.WorkflowRequestFeedbackID && manifest.Request != nil {
		return m.Requests.ResolveWorkflowRequest(ctx, answererID, sessionID, run, manifest, response)
	}
	// Declared intake is keyed by question while the request uses the phase ID.
	if def, ok := manifest.PhaseByID(phaseID); ok && len(def.Intake) > 0 {
		return m.resolveIntakeFeedback(ctx, answererID, sessionID, def, run, phaseID, response)
	}
	var ask runstate.CoordinatorAsk
	isToolAsk := false
	stamped, err := m.Vars.Stamp(ctx, runID, func(_ context.Context, run *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		if pending, ok := runstate.CoordinatorAskPendingFromVars(vars); ok && pending.ID == phaseID {
			if err := runstate.ValidateCoordinatorAskForResolution(run, pending, phaseID); err != nil {
				return nil, false, err
			}
			if pending.ResponseType != api.FeedbackResponseText && pending.ResponseType != api.FeedbackResponseSecret {
				return nil, false, fmt.Errorf("%w: %q", runstate.ErrNotChoicePhase, phaseID)
			}
			isToolAsk = true
			pending.State = runstate.CoordinatorAskAnswered
			pending.AnswerType = api.FeedbackResponseText
			pending.Response = response
			pending.ResolvedBy, pending.ResolvedByPersonID = "user", answererID
			now := time.Now().UTC()
			pending.AnsweredAt = &now
			vars = runstate.SetFeedbackResponse(vars, phaseID, response)
			vars = runstate.SetCoordinatorAsk(vars, pending)
			ask = pending
			vars = runstate.StampHitlConsulted(vars, run.CurrentPhase)
			return vars, true, nil
		}
		if !runstate.FeedbackPending(vars, phaseID) {
			return nil, false, runstate.ErrFeedbackNotPending
		}
		vars, ask = answerWorkflowQuestion(vars, run.ID, phaseID, answererID, api.FeedbackResponseText, nil, response)
		vars = runstate.SetFeedbackResponse(vars, phaseID, response)
		return vars, true, nil
	})
	if err != nil {
		return nil, err
	}
	if stamped == nil {
		return nil, runstate.ErrNotFound
	}
	if isToolAsk {
		actionoutcome.MarkAskAnswer(ctx)
	}
	m.Cards.answered.add(sessionID, ask)
	m.Cards.StampFeedbackAnswer(ctx, sessionID, runID, phaseID, response, answererID)
	return m.advanceAfterFeedback(ctx, stamped, phaseID, response)
}
func (m *Feedback) resolveIntakeFeedback(ctx context.Context, answererID, sessionID string, def workflowdef.PhaseDef, run *api.WorkflowRun, phaseID, response string) (*api.WorkflowRun, error) {
	var key string
	var card *api.Message
	var ask runstate.CoordinatorAsk
	stamped, err := m.Vars.Stamp(ctx, run.ID, func(_ context.Context, run *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		card = nil
		intakeKey, ok := runstate.PendingIntakeKey(def, vars)
		if !ok {
			return nil, false, runstate.ErrFeedbackNotPending
		}
		if !runstate.DecisionPending(vars, intakeKey) && !runstate.FeedbackPending(vars, intakeKey) && !runstate.FeedbackPending(vars, phaseID) {
			return nil, false, runstate.ErrFeedbackNotPending
		}
		key = intakeKey
		vars, ask = answerWorkflowQuestion(vars, run.ID, key, answererID, api.FeedbackResponseSingleChoice, []string{response}, response)
		vars, err := runstate.ApplyIntakeResponse(vars, def, phaseID, response)
		if err != nil {
			return nil, false, err
		}
		vars, card = runstate.StampPendingAnnouncement(run, vars)
		return vars, true, nil
	})
	if err != nil {
		return nil, err
	}
	if stamped == nil {
		return nil, runstate.ErrNotFound
	}
	m.Cards.answered.add(sessionID, ask)
	m.Cards.AppendAnnouncement(ctx, sessionID, card)
	m.Cards.StampFeedbackAnswer(ctx, sessionID, stamped.ID, key, response, answererID)
	return m.advanceAfterFeedback(ctx, stamped, key, response)
}
func (m *Feedback) ResolveUserDecision(ctx context.Context, sessionID, runID, phaseID string, choices []string, comment string) (*api.WorkflowRun, error) {
	if m == nil {
		return nil, fmt.Errorf("workflow manager not configured")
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
	if run.Status != api.WorkflowRunStatusRunning {
		if run.Status.IsTerminal() {
			return nil, fmt.Errorf("%w: %q", runstate.ErrDecisionNotPending, phaseID)
		}
		return nil, fmt.Errorf("%w: run %s is not running", runstate.ErrRevisionConflict, run.ID)
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return nil, err
	}
	def, ok := manifest.PhaseByID(phaseID)
	if !ok {
		// Declared intake cards use the intake key as PhaseID.
		cur, err := manifest.CurrentPhase(run)
		if err != nil {
			return nil, err
		}
		if runstate.IntakeContainsKey(cur, phaseID) {
			return m.resolveIntakeDecision(ctx, answerer.ID, sessionID, run, cur, phaseID, choices, comment)
		}
		return m.resolveSyntheticToolDecision(ctx, answerer.ID, sessionID, runID, phaseID, choices, comment)
	}
	fb := def.OnEnter.RequestUserFeedback
	if fb == nil || !fb.ResolvedResponseType().IsChoice() {
		return nil, fmt.Errorf("%w: %q", runstate.ErrNotChoicePhase, phaseID)
	}
	cleaned, err := cleanDecisionChoices(phaseID, fb.ResolvedResponseType(), fb.Options, fb.AllowOther, choices)
	if err != nil {
		return nil, err
	}
	answer := runstate.ComposeChoiceAnswer(cleaned, comment)
	var ask runstate.CoordinatorAsk
	stamped, err := m.Vars.Stamp(ctx, runID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		if !runstate.DecisionPending(vars, phaseID) {
			return nil, false, fmt.Errorf("%w: %q", runstate.ErrDecisionNotPending, phaseID)
		}
		vars, ask = answerWorkflowQuestion(vars, runID, phaseID, answerer.ID, fb.ResolvedResponseType(), cleaned, answer)
		if fb.ResolvedResponseType() == api.FeedbackResponseMultiChoice {
			return runstate.SetDecisionChoices(vars, phaseID, cleaned), true, nil
		}
		return runstate.SetDecisionChoice(vars, phaseID, cleaned[0]), true, nil
	})
	if err != nil {
		return nil, err
	}
	if stamped == nil {
		return nil, runstate.ErrNotFound
	}
	m.Cards.answered.add(sessionID, ask)
	m.Cards.StampFeedbackAnswer(ctx, sessionID, runID, phaseID, answer, answerer.ID)
	if fb.RejectsAnswer(cleaned) {
		m.NotifyResolved(ctx, sessionID, runID, phaseID, answer)
		if ctrl := manifest.Controls.OnDecisionReject; ctrl != nil {
			// The answer is stored, so it holds for the run as it is by now.
			ctx = runstate.WithoutExpectedRevision(ctx)
			if ctrl.Cancel {
				return m.Controls.Cancel(ctx, runID, "decision_rejected")
			}
			if ctrl.Pause {
				return m.Controls.Pause(ctx, runID, "decision_rejected")
			}
		}
		m.wakeResolved(ctx, stamped)
		return stamped, nil
	}
	return m.advanceAfterFeedback(ctx, stamped, phaseID, answer)
}
func (m *Feedback) resolveSyntheticToolDecision(ctx context.Context, answererID, sessionID, runID, phaseID string, choices []string, comment string) (*api.WorkflowRun, error) {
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
	var ask runstate.CoordinatorAsk
	var cleaned []string
	stamped, err := m.Vars.Stamp(ctx, runID, func(_ context.Context, run *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		pending, ok := runstate.CoordinatorAskPendingFromVars(vars)
		if !ok || pending.ID != phaseID {
			return nil, false, fmt.Errorf("%w: %q", runstate.ErrNotChoicePhase, phaseID)
		}
		if err := runstate.ValidateCoordinatorAskForResolution(run, pending, phaseID); err != nil {
			return nil, false, err
		}
		if !runstate.DecisionPending(vars, phaseID) {
			return nil, false, fmt.Errorf("%w: %q", runstate.ErrDecisionNotPending, phaseID)
		}
		ask = pending
		rt := pending.ResponseType
		if !rt.IsChoice() {
			return nil, false, fmt.Errorf("%w: %q", runstate.ErrNotChoicePhase, phaseID)
		}
		var err error
		if cleaned, err = cleanDecisionChoices(phaseID, rt, pending.Options, pending.AllowOther, choices); err != nil {
			return nil, false, err
		}
		if rt == api.FeedbackResponseMultiChoice {
			vars = runstate.SetDecisionChoices(vars, phaseID, cleaned)
		} else {
			vars = runstate.SetDecisionChoice(vars, phaseID, cleaned[0])
		}
		pending.State = runstate.CoordinatorAskAnswered
		pending.AnswerType = rt
		pending.Choices = append([]string(nil), cleaned...)
		pending.Response = runstate.ComposeChoiceAnswer(cleaned, comment)
		pending.ResolvedBy, pending.ResolvedByPersonID = "user", answererID
		now := time.Now().UTC()
		pending.AnsweredAt = &now
		vars = runstate.SetCoordinatorAsk(vars, pending)
		ask = pending
		return runstate.StampHitlConsulted(vars, run.CurrentPhase), true, nil
	})
	if err != nil {
		return nil, err
	}
	if stamped == nil {
		return nil, runstate.ErrNotFound
	}
	actionoutcome.MarkAskAnswer(ctx)
	m.Cards.answered.add(sessionID, ask)
	m.Cards.StampFeedbackAnswer(ctx, sessionID, runID, phaseID, ask.Response, answererID)
	return m.advanceAfterFeedback(ctx, stamped, phaseID, ask.Response)
}

// answerWorkflowQuestion records a person's answer for the model, before the
// phase takes it.
func answerWorkflowQuestion(vars map[string]any, runID, key, answererID string, form api.FeedbackResponseType, choices []string, response string) (map[string]any, runstate.CoordinatorAsk) {
	return runstate.AnswerWorkflowQuestion(vars, runID, key, runstate.CoordinatorAsk{
		AnswerType: form, Choices: choices, Response: response, ResolvedBy: "user", ResolvedByPersonID: answererID,
	})
}

func (m *Feedback) advanceAfterFeedback(ctx context.Context, run *api.WorkflowRun, phaseID, response string) (*api.WorkflowRun, error) {
	m.NotifyResolved(ctx, run.SessionID, run.ID, phaseID, response)
	advanced, err := m.Phases.TryAutoAdvance(runstate.WithExpectedRevision(ctx, run.Revision), run.ID)
	if err == nil {
		m.wakeResolved(ctx, advanced)
	}
	return advanced, err
}

// wakeResolved continues a workflow only after the feedback transition has settled.
func (m *Feedback) wakeResolved(ctx context.Context, run *api.WorkflowRun) {
	if run == nil || m.OnFeedbackWake == nil {
		return
	}
	// Feedback can start a child while leaving its parent paused.
	if run.Status == api.WorkflowRunStatusPausedOnChild {
		active, err := m.Runs.ActiveBySession(ctx, run.SessionID)
		if err != nil || active == nil || active.ParentRunID == nil || *active.ParentRunID != run.ID {
			return
		}
		run = active
	}
	if run.Status == api.WorkflowRunStatusRunning {
		m.OnFeedbackWake(ctx, run.SessionID)
	}
}

func (m *Feedback) NotifyResolved(ctx context.Context, sessionID, runID, phaseID, response string) {
	if m == nil {
		return
	}
	if m.OnFeedbackResolved != nil {
		m.OnFeedbackResolved(ctx, sessionID, runID, phaseID, response)
	}
	if run, err := m.Runs.Get(ctx, runID); err == nil && run != nil {
		m.Publication.PublishSession(ctx, run)
	}
}
func (m *Feedback) resolveIntakeDecision(ctx context.Context, answererID, sessionID string, run *api.WorkflowRun, def workflowdef.PhaseDef, intakeKey string, choices []string, comment string) (*api.WorkflowRun, error) {
	cleaned := make([]string, 0, len(choices))
	for _, c := range choices {
		if c = strings.TrimSpace(c); c != "" {
			cleaned = append(cleaned, c)
		}
	}
	if len(cleaned) != 1 {
		return nil, fmt.Errorf("%w: intake key %q expects exactly one choice", runstate.ErrDecisionChoiceInvalid, intakeKey)
	}
	answer := runstate.ComposeChoiceAnswer(cleaned, comment)
	var card *api.Message
	var ask runstate.CoordinatorAsk
	stamped, err := m.Vars.Stamp(ctx, run.ID, func(_ context.Context, run *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		card = nil
		if !runstate.DecisionPending(vars, intakeKey) {
			return nil, false, fmt.Errorf("%w: %q", runstate.ErrDecisionNotPending, intakeKey)
		}
		pending, ok := runstate.PendingIntakeKey(def, vars)
		if !ok || pending != intakeKey {
			return nil, false, fmt.Errorf("%w: %q", runstate.ErrDecisionNotPending, intakeKey)
		}
		vars, ask = answerWorkflowQuestion(vars, run.ID, intakeKey, answererID, api.FeedbackResponseSingleChoice, cleaned, answer)
		vars, err := runstate.ApplyIntakeResponse(vars, def, run.CurrentPhase, cleaned[0])
		if err != nil {
			return nil, false, err
		}
		vars, card = runstate.StampPendingAnnouncement(run, vars)
		return vars, true, nil
	})
	if err != nil {
		return nil, err
	}
	if stamped == nil {
		return nil, runstate.ErrNotFound
	}
	m.Cards.answered.add(sessionID, ask)
	m.Cards.AppendAnnouncement(ctx, sessionID, card)
	m.Cards.StampFeedbackAnswer(ctx, sessionID, stamped.ID, intakeKey, answer, answererID)
	return m.advanceAfterFeedback(ctx, stamped, intakeKey, answer)
}
func (m *Feedback) NotifyPending(ctx context.Context, sessionID string, vars map[string]any) {
	if m == nil || m.OnFeedbackPending == nil {
		return
	}
	if phaseID, ok := runstate.PendingFeedbackPhase(vars); ok {
		m.OnFeedbackPending(ctx, sessionID, phaseID)
		return
	}
	if phaseID, _, ok := runstate.PendingDecisionPhase(vars); ok {
		m.OnFeedbackPending(ctx, sessionID, phaseID)
	}
}

type Feedback struct {
	Runs               runstate.RunsRepository
	Resolver           *catalog.Resolver
	Vars               *runstate.Variables
	Phases             PhaseProgress
	Cards              *Cards
	Requests           *Requests
	Controls           *lifecycle.Commands
	Publication        *publication.Runs
	OnFeedbackPending  func(context.Context, string, string)
	OnFeedbackResolved func(context.Context, string, string, string, string)
	OnFeedbackWake     func(context.Context, string)
}

func (m *Feedback) NotifyPhasePending(ctx context.Context, sessionID, phaseID string) {
	if m != nil && m.OnFeedbackPending != nil {
		m.OnFeedbackPending(ctx, sessionID, phaseID)
	}
}

// cleanDecisionChoices drops blank choices and checks the rest against the
// response type and declared options.
func cleanDecisionChoices(phaseID string, rt api.FeedbackResponseType, options []string, allowOther bool, choices []string) ([]string, error) {
	cleaned := make([]string, 0, len(choices))
	for _, c := range choices {
		if c = strings.TrimSpace(c); c != "" {
			cleaned = append(cleaned, c)
		}
	}
	if len(cleaned) == 0 {
		return nil, fmt.Errorf("%w: no choice provided for %q", runstate.ErrDecisionChoiceInvalid, phaseID)
	}
	if rt == api.FeedbackResponseSingleChoice && len(cleaned) != 1 {
		return nil, fmt.Errorf("%w: single_choice phase %q expects exactly one choice", runstate.ErrDecisionChoiceInvalid, phaseID)
	}
	for _, c := range cleaned {
		if !workflowdef.OptionDeclared(options, c) && !allowOther {
			return nil, fmt.Errorf("%w: %q not in phase options", runstate.ErrDecisionChoiceInvalid, c)
		}
	}
	return cleaned, nil
}
