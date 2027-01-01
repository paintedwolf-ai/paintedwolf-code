package turnexecution

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/promptresult"
	sessionexecution "github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/postturn"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/spendguard"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/submissionstate"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

// RunTurnBusyWindowFaultForTest injects a panic after the busy transition.
var RunTurnBusyWindowFaultForTest func()

func (m *Service) Run(ctx context.Context, id string, in promptinput.Input) (resp *promptresult.Result, runErr error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}
	ctx, err := m.Execution.Attach(ctx, id)
	if err != nil {
		return nil, err
	}
	defer m.Execution.Cancel(id)
	sess, err := m.sessionStore.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	m.Execution.Know(sess)
	releaseRuntime, err := m.Execution.BeginProject(ctx, sess)
	if err != nil {
		return nil, err
	}
	defer releaseRuntime()
	// The project may have moved to another folder while the turn waited for it.
	if sess, err = m.sessionStore.Get(ctx, id); err != nil {
		return nil, err
	}
	if ctx, err = m.withTurnSettings(ctx, sess); err != nil {
		return nil, err
	}

	if in.Continuation, err = m.continuesTurn(ctx, sess, in); err != nil {
		return nil, err
	}
	if err := m.checkTurnAdmission(ctx, id, sess, in); err != nil {
		return nil, err
	}

	hostTurn := in.IsHostTurn()
	routed, runnable, handled, err := m.prepareTurnRouting(ctx, id, sess, in)
	if handled || err != nil {
		return routed.response, err
	}
	sess, in, text := routed.sess, routed.in, routed.text
	turnExecution, err := m.Turns.Begin(ctx, sess, in)
	if err != nil {
		return nil, err
	}
	submissionstate.MarkTurnStored(ctx)
	records := m.Coordinator.CoordinatorLoop().Outcomes.For(id)
	ctx, outcome := actionoutcome.BeginTurn(ctx, records.Turns, id, turnExecution.Turn.ID)
	outcome.RecoverNotice(&records.Notices, in.RecoveryContinuationID)
	defer m.Execution.ClaimTurn(sess.ProjectID, turnExecution.Turn.ID)()
	finishPromptExecution := m.Coordinator.CoordinatorLoop().Admission.BeginPromptExecution(ctx, id)
	defer finishPromptExecution()
	ctx = workercontext.WithJob(ctx, in.WorkerJobID)
	finalOutputID, closeoutID := "", ""
	opened := false
	defer func() {
		// A stop that comes before the opening message leaves its text in the chat.
		if !opened && in.SubmissionMessageID() != "" && errors.Is(context.Cause(ctx), sessionexecution.ErrUserCancelled) {
			runErr = errors.Join(runErr, m.Transcript.KeepUserMessage(context.WithoutCancel(ctx), id, in, nil))
		}
		resp, runErr = m.finishTurn(ctx, turnExecution, finalOutputID, resp, runErr, outcome)
	}()

	if hostTurn {
		if err := m.Coordinator.CoordinatorLoop().Subscriptions.AdmitWakeTurn(ctx, id, turnExecution.Turn.ID); err != nil {
			return nil, err
		}
	}
	if err := m.Chats.UnarchiveOnPrompt(ctx, sess); err != nil {
		return nil, err
	}
	turnWasIdle := sess.Status != api.SessionStatusBusy
	if turnWasIdle {
		if err := m.sessionStore.SetSessionStatus(ctx, id, api.SessionStatusBusy); err != nil {
			return nil, err
		}
	}
	m.SubmissionState.MarkTurnBegan(ctx)
	finishPromptRegistered := false
	defer func() {
		if finishPromptRegistered {
			return
		}
		if err := m.Settlement.Settle(context.WithoutCancel(ctx), id, m.Settlement.Disposition(true)); err != nil {
			resp = nil
			runErr = errors.Join(runErr, fmt.Errorf("mark panicked prompt session idle: %w", err))
		}
	}()
	defer func() {
		if r := recover(); r != nil {
			slog.ErrorContext(ctx, "session turn panicked", "session_id", id,
				"panic", fmt.Sprintf("%v", r), "stack", string(debug.Stack()))
			resp = nil
			runErr = errors.Join(runErr, fmt.Errorf("panic preparing turn: %v", r))
		}
	}()
	if RunTurnBusyWindowFaultForTest != nil {
		RunTurnBusyWindowFaultForTest()
	}
	finishPreparing := m.Status.Preparing(ctx, sess, id)
	defer finishPreparing()
	newUserTurn := !hostTurn && !in.Continuation && turnWasIdle
	defer m.Clocks.Begin(ctx, id, newUserTurn)()
	ctx = curationctx.WithSession(ctx, curationctx.Session{
		SessionID:       id,
		ProjectID:       sess.ProjectID,
		OwnerPersonID:   sess.OwnerPersonID,
		Posture:         string(sess.Posture),
		Agent:           sess.AgentType,
		ParentSessionID: sess.ParentSessionID,
		ProjectDir:      sess.WorkspacePath,
	})
	m.Closeouts.BeginPrompt(ctx, sess, in)
	if m.Preparation != nil && m.Preparation.Profiles != nil {
		_ = m.Preparation.Profiles.EffectiveApprovalPosture(ctx, sess)
	}
	m.Settlement.Begin(id, m.Guidance.PendingIDs(ctx, id)...)
	userPrompt := strings.TrimSpace(text)
	if !hostTurn && (strings.TrimSpace(in.Text) != "" || len(in.ArtifactIDs) > 0) {
		m.Coordinator.CoordinatorLoop().Waits.InterruptSleep(ctx, id)
	}
	promptFailed := true
	defer func() {
		if err := m.Settlement.Finish(ctx, id, promptFailed, hostTurn, closeoutID); err != nil {
			resp = nil
			runErr = errors.Join(runErr, err)
		}
		if held := m.holdUnread(ctx, sess, runErr); held != nil {
			resp, runErr = held, nil
		}
	}()
	finishPromptRegistered = true
	m.writeOwedNotices(ctx, sess)
	if runnable != nil {
		if err := m.Transcript.KeepUserMessage(context.WithoutCancel(ctx), id, in, nil); err != nil {
			return nil, err
		}
		opened = true
		return nil, runnable
	}
	openingMessageID, err := m.Instructions.Apply(ctx, id, in)
	if err != nil {
		return nil, err
	}
	opened = true
	if newUserTurn {
		m.Clocks.Anchor(ctx, id, openingMessageID)
	}
	if err := m.turnStore.CheckpointTurn(ctx, turnExecution.Turn.ID, turnExecution.Attempt.ID, store.TurnPhaseModel, "{}"); err != nil {
		return nil, err
	}
	if !hostTurn {
		defer m.Curation.Begin(ctx, sess, userPrompt)()
	}
	ctx = curationctx.WithLane(ctx)
	m.Status.PublishBusy(ctx, sess, userPrompt, hostTurn, turnWasIdle)

	execution, err := m.executePromptRun(ctx, sess, id, in, turnExecution, openingMessageID, userPrompt, hostTurn, finishPreparing)
	finalOutputID, closeoutID = execution.FinalOutputID, execution.CloseoutID
	if err != nil {
		return execution.Response, err
	}
	promptFailed = false
	return execution.Response, nil
}

// continuesTurn reports whether the prompt goes on with a turn. A person's
// prompt needs one that is running. In an idle session, for example after a
// restart, it does so only when the chat holds it as direction inside its turn.
// Admission and refusal read the answer.
func (m *Service) continuesTurn(ctx context.Context, sess *api.Session, in promptinput.Input) (bool, error) {
	if !in.Continuation || !in.IsUserTurn() || sess.Status == api.SessionStatusBusy {
		return in.Continuation, nil
	}
	return m.Transcript.HoldsContinuation(ctx, sess.ID, in)
}

// withTurnSettings adds the settings overlays and the thinking policy of the session's folders.
func (m *Service) withTurnSettings(ctx context.Context, sess *api.Session) (context.Context, error) {
	ctx, err := m.Workspace.WithOverlays(ctx, sess)
	if err != nil {
		return nil, err
	}
	if m.llmSvc != nil && m.llmSvc.Policy != nil {
		overlayRoots, err := m.Workspace.SettingsRoots(ctx, sess)
		if err != nil {
			return nil, err
		}
		policy, policyErr := m.llmSvc.Policy.GetForProjectRoots(overlayRoots)
		if policyErr != nil {
			return nil, policyErr
		}
		ctx = llm.WithThinkingPolicy(ctx, policy)
	}
	return ctx, nil
}

// writeOwedNotices keeps no turn from its work: what fails stays owed.
func (m *Service) writeOwedNotices(ctx context.Context, sess *api.Session) {
	if m.owedNotices == nil || sess.IsWorkerChild() {
		return
	}
	if err := m.owedNotices(ctx, sess.ProjectID, sess.ID); err != nil {
		slog.WarnContext(ctx, "write owed notices", "session_id", sess.ID, "error", err)
	}
}

// routedRequest is a user prompt after slash commands and workflow requests
// saw it: the response when one of them handled it, otherwise the session and
// input the turn runs with, and its instruction text.
type routedRequest struct {
	response *promptresult.Result
	sess     *api.Session
	in       promptinput.Input
	text     string
}

// prepareTurnRouting runs slash/workflow routing and checks whether the turn's
// workflow is runnable. A person's message is stored before its turn is held; a
// wake is kept by the caller, and a worker's round by its attempts.
func (m *Service) prepareTurnRouting(ctx context.Context, id string, sess *api.Session, in promptinput.Input) (routedRequest, error, bool, error) {
	out := routedRequest{sess: sess, in: in, text: in.UserInstruction()}
	var unreadErr error
	if in.IsUserTurn() {
		routed, handled, err := m.routeUserRequest(ctx, id, sess, in, out.text)
		if handled || (err != nil && !isUnread(err)) {
			return routed, nil, handled, err
		}
		if err != nil {
			unreadErr = err
		} else {
			out = routed
		}
	}
	runnable := unreadErr
	if runnable == nil {
		runnable = m.assertRunnable(ctx, id)
	}
	if runnable != nil && (in.IsHostTurn() || out.sess.IsWorkerChild() || !isUnread(runnable)) {
		return routedRequest{}, nil, false, runnable
	}
	return out, runnable, false, nil
}

// routeUserRequest offers a user prompt to slash commands, then to workflow
// requests, before a turn opens. Either may answer the prompt itself; a
// workflow may also rewrite its text or change the session posture.
func (m *Service) routeUserRequest(ctx context.Context, id string, sess *api.Session, in promptinput.Input, text string) (routedRequest, bool, error) {
	if m.slash != nil {
		if resp, handled, err := m.slash.TrySlashPrompt(submissionstate.WithPrompt(ctx, id), id, text, in.SubmissionMessageID()); handled {
			return routedRequest{response: resp}, true, err
		}
	}
	if m.requests == nil {
		return routedRequest{sess: sess, in: in, text: text}, false, nil
	}
	prepared, workflowResp, handled, err := m.requests.PrepareUserRequest(ctx, id, text)
	if err != nil {
		return routedRequest{}, false, err
	}
	if handled {
		if in.SubmissionMessageID() != "" && (len(in.ContentParts) > 0 || len(in.ArtifactIDs) > 0) {
			return routedRequest{response: workflowResp}, true, m.Transcript.KeepUserMessage(context.WithoutCancel(ctx), id, in, nil)
		}
		return routedRequest{response: workflowResp}, true, nil
	}
	// Workflow attachment can change the session posture.
	sess, err = m.sessionStore.Get(ctx, id)
	if err != nil {
		return routedRequest{}, false, err
	}
	if prepared != text {
		in.Text = prepared
		text = prepared
	}
	return routedRequest{sess: sess, in: in, text: text}, false, nil
}

func (m *Service) checkTurnAdmission(ctx context.Context, id string, sess *api.Session, in promptinput.Input) error {
	if m.grounding != nil && m.grounding.IsEscalated(id) {
		return guidance.ErrGroundingEscalated
	}

	if err := m.Spend.Check(ctx, id, sess); err != nil {
		if errors.Is(err, spendguard.ErrCeiling) {
			return m.refuseTurn(context.WithoutCancel(ctx), id, sess, in, err)
		}
		slog.WarnContext(ctx, "check spend ceiling", "session_id", id, "error", err)
	}
	return nil
}

// refuseTurn keeps a refused prompt in the chat. It opens the turn first, because
// only a turn tells which prompts one message was sent with, and ends it. When the
// turn cannot open, the text and all linked receipt failures commit in one
// transaction so a crash cannot leave part of a linked turn open.
func (m *Service) refuseTurn(ctx context.Context, id string, sess *api.Session, in promptinput.Input, refusal error) error {
	if in.IsHostTurn() || in.SubmissionMessageID() == "" {
		return refusal
	}
	turn, err := m.Turns.Begin(ctx, sess, in)
	if err != nil {
		ids := refusedSubmissionIDs(in)
		var settle func(*sql.Tx) error
		if m.submissions != nil && len(ids) > 0 {
			failure := store.PromptSubmissionFailureFromError(refusal)
			settle = func(tx *sql.Tx) error {
				return m.submissions.FailRefusedPromptsTx(ctx, tx, ids, failure)
			}
		}
		if preserveErr := m.Transcript.KeepUserMessage(ctx, id, in, settle); preserveErr != nil {
			return errors.Join(refusal, err, preserveErr, store.ErrSettlementPending)
		}
		return errors.Join(refusal, err)
	}
	if preserveErr := m.Transcript.KeepUserMessage(ctx, id, in, nil); preserveErr != nil {
		return errors.Join(refusal, preserveErr, store.ErrSettlementPending)
	}
	return errors.Join(refusal, m.Turns.Finish(ctx, turn, "", nil, refusal))
}

func refusedSubmissionIDs(in promptinput.Input) []string {
	if len(in.SubmissionIDs) > 0 {
		return in.SubmissionIDs
	}
	if id := strings.TrimSpace(in.SubmissionID); id != "" {
		return []string{id}
	}
	return nil
}

func (m *Service) finishTurn(ctx context.Context, execution store.TurnExecution, outputID string, resp *promptresult.Result, runErr error, outcome *actionoutcome.Turn) (*promptresult.Result, error) {
	source := lifecycle.CancellationSource(runErr)
	if source != "" {
		cause := runErr
		if errors.Is(context.Cause(ctx), sessionexecution.ErrUserCancelled) {
			source = api.TurnCancellationSourceUser
		} else if m.Settlement.Disposition(true) == api.SessionIdleDispositionInterrupted {
			source = api.TurnCancellationSourceShutdown
		} else if source == api.TurnCancellationSourceHost && lifecycle.IsHostContinuation(context.Cause(ctx)) && !errors.Is(cause, lifecycle.ErrHostContinuation) {
			cause = lifecycle.ErrHostContinuation
		}
		runErr = lifecycle.Interruption{Source: source, Cause: cause}
	}
	outcomeErr := runErr
	if err := m.Turns.Finish(ctx, execution, outputID, resp, runErr); err != nil {
		source = ""
		outcomeErr = err
		resp = nil
		runErr = errors.Join(runErr, err)
	}
	outcome.Finish(resp, outcomeErr, source)
	return resp, runErr
}

type promptRunExecution struct {
	Response      *promptresult.Result
	FinalOutputID string
	CloseoutID    string
}

func (m *Service) executePromptRun(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	in promptinput.Input,
	turn store.TurnExecution,
	openingMessageID string,
	userPrompt string,
	hostTurn bool,
	finishPreparing func(),
) (promptRunExecution, error) {
	var execution promptRunExecution
	// A stopped or failed turn leaves its undecided draft behind without a recovery.
	if err := m.Transcript.WithdrawUnsettledDrafts(ctx, sessionID); err != nil {
		return execution, err
	}
	if m.ToolResults != nil {
		if err := m.ToolResults.ReconcileToolResults(ctx, sessionID); err != nil {
			return execution, err
		}
	}
	assembly, err := m.Preparation.Build(ctx, sess, sessionID, in, openingMessageID)
	if err != nil {
		return execution, err
	}
	if err := m.Authorization.Seal(ctx, sess, assembly.ProfileID, assembly.ToolCtx.Identity.WorkerJobID); err != nil {
		m.Guidance.Emit(ctx, sessionID, anchor.AuthzSealFailed, anchor.Envelope{})
		execution.Response = nil
		return execution, err
	}
	finishPreparing()

	if in.IsUserTurn() && openingMessageID != "" && userPrompt != "" {
		ctx = llm.WithOpeningUserScreen(ctx, sessionID, sess.ProjectID, api.Message{
			ID: openingMessageID, Content: strings.TrimSpace(in.Text), ContentParts: in.ContentParts,
		}, func(ctx context.Context, before, tracked api.Message) error {
			return m.Transcript.ApplyTrackedUserMessage(ctx, sessionID, before, tracked)
		})
	}

	result, err := m.Coordinator.RunPrompt(ctx, promptloop.PromptRunInput{
		SessionID:    sessionID,
		TurnID:       turn.Turn.ID,
		AttemptID:    turn.Attempt.ID,
		Session:      sess,
		History:      assembly.History,
		ProfileID:    assembly.ProfileID,
		UserPrompt:   userPrompt,
		HostTurn:     hostTurn,
		HostSignalID: in.HostSignalID(),
		ProseFinish:  in.ProseFinish,
		ToolCtx:      assembly.ToolCtx,
		Machine:      assembly.Machine,
	})
	if err != nil {
		return execution, err
	}
	execution.FinalOutputID = result.LastOutputID
	if err := m.PostTurn.After(toolreach.WithRequest(ctx, result.Reach), postturn.Ended{
		SessionID: sessionID, ProfileID: assembly.ProfileID, AnswerID: result.LastAssistantID, Tools: result.TurnTools, Parked: result.Parked,
	}); err != nil {
		return execution, err
	}
	checkpointJSON, err := store.FinalizingCheckpoint(result.LastAssistantID, result.LastOutputID)
	if err != nil {
		return execution, err
	}
	if err := m.turnStore.SealTurnCloseout(ctx, store.TurnCloseoutCommit{
		TurnID: turn.Turn.ID, AttemptID: turn.Attempt.ID, OutputID: result.LastOutputID,
		Message: result.Closeout, CheckpointJSON: checkpointJSON,
	}); err != nil {
		return execution, err
	}
	if result.Closeout != nil {
		execution.CloseoutID = result.Closeout.ID
	}
	if strings.TrimSpace(result.LastAssistantID) == "" {
		if result.Outcome == promptresult.OutcomeOutputTruncated || result.Outcome == promptresult.OutcomeSpendLimit {
			execution.Response = m.recordNoAssistantOutcome(sessionID, result)
		}
		return execution, nil
	}

	_ = m.History.ScheduleChunks(ctx, sess)
	m.Status.PublishAssistant(ctx, sessionID, result.LastAssistantContent)
	execution.Response = m.recordPromptOutcome(ctx, sessionID, result)
	return execution, nil
}

func isUnread(err error) bool {
	var unread *noticeerr.UnreadError
	return errors.As(err, &unread)
}

// holdUnread ends a coordinator's turn as held when its workflow could not be
// read: a failed read is no failed turn, so the next wake may open another. A
// worker's failed round has its own attempts.
func (m *Service) holdUnread(ctx context.Context, sess *api.Session, runErr error) *promptresult.Result {
	if !isUnread(runErr) || sess.IsWorkerChild() || ctx.Err() != nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	slog.WarnContext(ctx, "turn held: workflow could not be read", "session_id", sess.ID, "error", runErr)
	blocked := m.Settlement.Hold(ctx, sess.ID)
	notice := api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleSystem, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
		Kind: api.MessageKindCloseoutBlocked, HostSignalID: blocked.Code,
		Visibility: api.MessageVisibilityTranscript, Content: blocked.Notice, CreatedAt: time.Now().UTC(),
	}
	if err := m.Transcript.AppendPlain(ctx, sess.ID, notice); err != nil {
		notice.ID = ""
		slog.WarnContext(ctx, "write notice of held turn", "session_id", sess.ID, "error", err)
	}
	return &promptresult.Result{MessageID: notice.ID, Outcome: promptresult.OutcomeCloseoutBlocked, CloseoutBlocked: blocked}
}

// recordNoAssistantOutcome carries typed outcome fields for truncated or
// spend-limit turns that produced no assistant message without publishing
// prose, turning the turn into a closeout refusal, or recording stale
// eligible/side-reply completion in settlement.
func (m *Service) recordNoAssistantOutcome(sessionID string, result *promptloop.PromptRunResult) *promptresult.Result {
	if result.Eligibility != nil && !result.Eligibility.AllowsOrdinaryCompletion() && !result.Eligibility.IsSideReply() {
		m.Settlement.NoteEligibility(sessionID, result.Eligibility)
	}
	return &promptresult.Result{
		Outcome:         result.Outcome,
		OutputTruncated: result.OutputTruncated,
		CloseoutBlocked: result.CloseoutBlocked,
		Eligibility:     result.Eligibility,
		Reach:           result.Reach,
	}
}

func (m *Service) recordPromptOutcome(ctx context.Context, sessionID string, result *promptloop.PromptRunResult) *promptresult.Result {
	if result.Eligibility != nil {
		m.Settlement.NoteEligibility(sessionID, result.Eligibility)
	}
	if result.IsCloseoutBlocked() {
		m.Settlement.NoteCloseoutBlocked(sessionID, result.CloseoutBlocked)
		if m.Guidance != nil {
			m.Guidance.Emit(ctx, sessionID, anchor.GateBlocked, anchor.Envelope{})
		}
	}
	return &promptresult.Result{
		MessageID:       result.LastAssistantID,
		Reach:           result.Reach,
		Outcome:         result.Outcome,
		CloseoutBlocked: result.CloseoutBlocked,
		OutputTruncated: result.OutputTruncated,
		Eligibility:     result.Eligibility,
	}
}
