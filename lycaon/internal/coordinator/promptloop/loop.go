package promptloop

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/hostctx"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerprogress"
	"github.com/lycaon/lycaon/pkg/api"
)

// PromptLoop runs coordinator/worker tool iteration and LLM completion streaming.
type PromptLoop struct {
	Context    *promptContext
	Model      *modelTurn
	Tools      *toolInvocations
	Batch      *toolBatch
	Closeout   *turnCloseout
	Projection *turnProjection
	Nudges     *turnNudges
	Control    *turnControl
	Inbox      *turnInbox
}

type PromptLoopDeps struct {
	Context    ContextDeps
	Model      ModelDeps
	Tools      ToolsDeps
	Closeout   CloseoutDeps
	Projection ProjectionDeps
	Nudges     NudgesDeps
	Control    ControlDeps
	Inbox      InboxDeps
}

type PromptRunInput struct {
	SessionID, TurnID, AttemptID string
	Session                      *api.Session
	History                      []api.Message
	ProfileID, UserPrompt        string
	HostTurn                     bool
	// HostSignalID names the host kick a host turn delivers.
	HostSignalID string
	// ProseFinish is a forced closeout for the whole run.
	ProseFinish bool
	ToolCtx     tools.ToolContext
	Machine     inject.Machine
}

// PromptRunResult is the loop output consumed by Manager post-hooks.
type PromptRunResult struct {
	Closeout             *api.Message
	LastAssistantID      string
	LastOutputID         string
	LastAssistantContent string
	TurnTools            []string
	// Reach is what the final model request could call.
	Reach                toolreach.Request
	TasksDispatchedCount int
	Outcome              promptresult.Outcome
	OutputTruncated      *promptresult.OutputTruncatedOutcome
	CloseoutBlocked      *promptresult.CloseoutBlocked
	Eligibility          *promptresult.EligibilityDisposition
}

type promptLoopSetup struct {
	sess       *api.Session
	sessionID  string
	profileID  string
	userPrompt string
	state      *promptLoopTurnState
	limits     settings.SessionLimits
	maxIter    int
	completed  int
}

func (l *PromptLoop) Run(ctx context.Context, in PromptRunInput) (*PromptRunResult, error) {
	setup, err := l.preparePromptLoop(ctx, in)
	if err != nil {
		return nil, err
	}
	result, err := l.runPreparedPromptLoop(ctx, in, setup)
	if repair, repairErr := l.prepareCloseoutRepair(ctx, setup, err); repairErr != nil {
		return nil, repairErr
	} else if repair {
		result, err = l.runPreparedPromptLoop(ctx, in, setup)
	}
	if err != nil {
		return l.Closeout.settleCloseoutBlocked(ctx, in, setup, err)
	}
	if err := l.Closeout.capturePromptRunCloseout(ctx, setup.state, result); err != nil {
		return nil, err
	}
	return result, nil
}

func (l *PromptLoop) runPreparedPromptLoop(ctx context.Context, in PromptRunInput, setup *promptLoopSetup) (*PromptRunResult, error) {
	sess, id := setup.sess, setup.sessionID
	profileID, userPrompt := setup.profileID, setup.userPrompt
	st := setup.state
	maxIter, completed := setup.maxIter, setup.completed
	var closeoutNudgeSent bool
	var loopExit loopExitKind

	firstModelTurn := st.turnsRanThisRun == 0
	baseToolCtx := in.ToolCtx
loop:
	for completed < maxIter {
		step := completed
		authority, err := l.Context.roundAuthority(ctx, sess, baseToolCtx.Source.ReadOnly)
		if err != nil {
			return nil, err
		}
		previous := sess.Mode
		sess, err = l.Context.applyRoundAuthority(ctx, sess, authority, profileID, st)
		if err != nil {
			return nil, err
		}
		setup.sess = sess
		in.ToolCtx = authority.toolContext(baseToolCtx)
		sentBeforeCall, err := l.Inbox.takeTurnInput(ctx, id, st, &userPrompt)
		if err != nil {
			return nil, err
		}
		if sentBeforeCall {
			if err := l.retirePendingMidTurnNoteRepair(ctx, id, st); err != nil {
				return nil, err
			}
		}
		modeUpgraded := l.Context.observeModeUpgrade(sess, id, previous, authority.Mode, st.history)
		if sentBeforeCall || !firstModelTurn || previous != authority.Mode || modeUpgraded {
			err = l.Context.refreshCoordinatorSurface(ctx, sess, id, profileID, st)
			if err != nil {
				return nil, err
			}
		}
		if shouldDeliverAgentEnabledNudge(sess, previous, authority, st) {
			st.history, err = l.appendAgentEnabledNudge(ctx, sess, id, profileID, st)
			if err != nil {
				return nil, err
			}
		}
		firstModelTurn = false
		turnCtx := hostctx.WithRoundMode(ctx, id, authority.Mode)
		if guard.IsCoordinatorProfile(profileID) && st.coordinatorFrameReady {
			turnCtx = toolpolicy.WithCoordinatorTurnFrame(turnCtx, &st.coordinatorFrame)
		}
		spend, err := l.Nudges.applySpendCeiling(turnCtx, sess, id, profileID, userPrompt, maxIter, in, st)
		if err != nil {
			return nil, err
		}
		if spend.Finished != nil {
			return spend.Finished, nil
		}
		if l.Control.Deps.WorkerGracefulCancelPending != nil && sess.IsWorkerChild() {
			reason, pending, stopErr := l.Control.Deps.WorkerGracefulCancelPending(turnCtx, sess)
			if stopErr != nil {
				return nil, stopErr
			}
			if pending {
				loopExit = loopExitGracefulCancel
				closedHistory, aid, content, cerr := l.Closeout.runEarlyTurnCloseout(turnCtx, sess, id, profileID, userPrompt, st.history, maxIter, TurnCloseoutCanceled, reason, false, in, st)
				if cerr != nil {
					return nil, cerr
				}
				st.history = closedHistory
				if aid != "" {
					st.lastAssistantID = aid
					st.lastAssistantContent = content
					st.proseFinishDelivered = true
				}
				break loop
			}
		}
		if l.Control.Deps.AssertRunnable != nil {
			if err := l.Control.Deps.AssertRunnable(turnCtx, id); err != nil {
				if stopsAnsweredTurn(st.lastAssistantID, err) {
					loopExit = loopExitAssertRunnable
					break
				}
				return nil, err
			}
		}

		landingCloseout, err := l.Closeout.applyLandingAdvisories(turnCtx, sess, id, profileID, step, maxIter, spend.Runway, spend.WindDown, st)
		if err != nil {
			return nil, err
		}
		if landingCloseout {
			closeoutNudgeSent = true
		}

		assistantMsg, completion, err := l.Model.runAssistantStreamTurn(turnCtx, id, sess, st.history, st, profileID, step, maxIter, in.HostTurn)
		if err != nil {
			if finalTurnGaveNoAnswer(turnCtx, err, st) && l.Closeout.canCloseWithoutAnswer(sess) {
				if _, cerr := l.Closeout.endWithClosing(turnCtx, sess, id, st.turnSurfaceID, st); cerr != nil {
					return nil, cerr
				}
				loopExit = loopExitCompleted
				break
			}
			retry, exit, serr := l.Nudges.handleStreamTurnError(turnCtx, sess, id, err, completion, st)
			if serr != nil {
				return nil, serr
			}
			if retry {
				continue
			}
			loopExit = exit
			break
		}
		if l.Context.Deps.CommitTurnContext != nil {
			if err := l.Context.Deps.CommitTurnContext(turnCtx, id, assistantMsg.ID, st.takeDeliveredRequest()); err != nil {
				return nil, err
			}
		}
		if err := l.Model.commitCompletionCue(turnCtx, st); err != nil {
			return nil, err
		}
		// Persist worker progress at round boundaries.
		completed = step + 1
		st.turnsRanThisRun++
		if sess.IsWorkerChild() {
			var usage *api.WorkerContextUsage
			if completion != nil {
				usage = l.Nudges.workerContextUsage(turnCtx, sess, completion.ContextInputTokens())
			}
			l.Nudges.publishWorkerProgress(turnCtx, sess, st.workerJobID, st.progress().CompleteRound(completed, usage), true)
			st.consumptionTold = l.Nudges.maybeConsumptionNotice(turnCtx, sess, st.workerJobID, st.consumptionTold, completed)
		}
		if sent, sendErr := l.handleInterveningUserSend(turnCtx, id, st, &userPrompt, assistantMsg.Content, true); sendErr != nil {
			return nil, sendErr
		} else if sent {
			continue
		}
		turnResult, err := l.processPromptLoopAssistantTurn(turnCtx, sess, id, in, step, maxIter, st.turnSurfaceID, userPrompt, st, assistantMsg, completion)
		if err != nil {
			return nil, err
		}
		if sent, sendErr := l.handleInterveningUserSend(turnCtx, id, st, &userPrompt, "", false); sendErr != nil {
			return nil, sendErr
		} else if sent {
			continue
		}
		if turnResult.continueLoop {
			continue
		}
		if turnResult.breakLoop {
			loopExit = turnResult.exit
			break
		}
	}

	closeoutCtx := hostctx.WithRoundMode(ctx, id, sess.Mode)
	return l.finalizePromptLoopRun(closeoutCtx, sess, id, profileID, userPrompt, maxIter, closeoutNudgeSent, loopExit, in, st)
}

// stopsAnsweredTurn reports whether a turn that has an answer ends with it: its
// run was stopped. A run that could not be read was not, and ends the turn held.
func stopsAnsweredTurn(assistantMessageID string, err error) bool {
	var unread *noticeerr.UnreadError
	return strings.TrimSpace(assistantMessageID) != "" && !errors.As(err, &unread)
}

// handleInterveningUserSend drains any queued user send that arrived during a
// model or tool step, retiring any pending mid-turn note repair target and
// optionally withdrawing an uncommitted coordinator draft.
func (l *PromptLoop) handleInterveningUserSend(
	ctx context.Context,
	sessionID string,
	st *promptLoopTurnState,
	userPrompt *string,
	draftContent string,
	withdrawDraft bool,
) (bool, error) {
	sent, err := l.Inbox.takeUserSend(ctx, sessionID, st, userPrompt)
	if err != nil || !sent {
		return sent, err
	}
	if err := l.retirePendingMidTurnNoteRepair(ctx, sessionID, st); err != nil {
		return false, err
	}
	if withdrawDraft {
		if err := l.Nudges.withdrawCoordinatorDraft(context.WithoutCancel(ctx), sessionID, st, draftContent); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (l *turnInbox) takeTurnInput(ctx context.Context, id string, st *promptLoopTurnState, userPrompt *string) (bool, error) {
	sent, err := l.takeUserSend(ctx, id, st, userPrompt)
	if err != nil {
		return false, err
	}
	if err := l.takeDecisions(ctx, id, st); err != nil {
		return sent, err
	}
	if err := l.takePolicyFeedback(ctx, id, st); err != nil {
		return sent, err
	}
	return sent, l.takePhaseGuidance(ctx, id, st)
}

func (l *turnInbox) takeDecisions(ctx context.Context, sessionID string, state *promptLoopTurnState) error {
	if l.Deps.TakeDecisions == nil {
		return nil
	}
	messages, err := l.Deps.TakeDecisions(ctx, sessionID)
	if err != nil {
		return err
	}
	state.history = append(state.history, messages...)
	return nil
}

func (l *turnInbox) takeUserSend(
	ctx context.Context,
	sessionID string,
	st *promptLoopTurnState,
	userPrompt *string,
) (bool, error) {
	if l == nil || l.Deps.TakeUserSend == nil || st == nil {
		return false, nil
	}
	messages, err := l.Deps.TakeUserSend(ctx, sessionID)
	if err != nil {
		return false, err
	}
	if len(messages) == 0 {
		return false, nil
	}
	if l.Closeout.Deps.BeginCloseoutIntent != nil {
		l.Closeout.Deps.BeginCloseoutIntent(ctx, sessionID)
	}
	st.closeoutRetry = closeoutRetryState{}
	st.history = append(st.history, messages...)
	for _, msg := range messages {
		instruction := strings.TrimSpace(api.MessageUserInstructionContent(msg))
		if instruction == "" {
			continue
		}
		if strings.TrimSpace(*userPrompt) == "" {
			*userPrompt = instruction
		} else {
			*userPrompt = strings.TrimSpace(*userPrompt) + "\n\n" + instruction
		}
	}
	st.lastAssistantID = ""
	st.lastAssistantContent = ""
	st.output.id = ""
	st.proseFinish = false
	st.clearBlockedStreak()
	return true, nil
}

func (l *PromptLoop) preparePromptLoop(ctx context.Context, in PromptRunInput) (*promptLoopSetup, error) {
	if l == nil {
		return nil, fmt.Errorf("prompt loop not configured")
	}
	setup := &promptLoopSetup{
		sess: in.Session, sessionID: in.SessionID, profileID: in.ProfileID,
		userPrompt: in.UserPrompt, state: &promptLoopTurnState{
			history: in.History, machine: in.Machine, turnID: in.TurnID, attemptID: in.AttemptID,
		},
	}
	if err := l.Projection.seedModelIteration(ctx, in.AttemptID, setup.state); err != nil {
		return nil, err
	}
	setup.state.markCarried(in.History)
	if err := l.reconcileMidTurnNoteRepairOnStart(ctx, setup.sess, setup.sessionID, setup.state); err != nil {
		return nil, err
	}
	if guard.IsCoordinatorProfile(setup.profileID) && l.Closeout.Deps.CloseoutStallState != nil {
		retained := l.Closeout.Deps.CloseoutStallState(ctx, setup.sessionID)
		setup.state.closeoutRetry = closeoutRetryState{
			attempt: retained.Attempt, documentAttempt: retained.DocumentAttempt, prevKey: retained.PrevKey, codes: retained.ForcedBy,
		}
	}
	setup.limits = settings.DefaultSessionLimits()
	if l.Context.Deps.Limits != nil {
		limits, err := l.Context.Deps.Limits(ctx, setup.sess)
		if err != nil {
			return nil, err
		}
		setup.limits = limits
	}
	setup.state.limits = setup.limits
	if err := l.Context.refreshCoordinatorSurface(
		ctx, setup.sess, setup.sessionID, setup.profileID, setup.state); err != nil {
		return nil, err
	}
	setup.maxIter = surface.EffectivePromptLoopIterations(setup.limits, setup.state.turnSurfaceID)
	if setup.sess.IsWorkerChild() {
		setup.maxIter = workerRoundIterations
	}
	setup.state.workerJobID = strings.TrimSpace(in.ToolCtx.Identity.WorkerJobID)
	setup.state.workerProgress = workerprogress.NewTracker(l.Nudges.seededWorkerProgress(ctx, setup.sess, setup.state.workerJobID))
	setup.completed = setup.state.progress().ToolLoopsUsed()
	setup.state.proseFinish = in.ProseFinish
	return setup, nil
}

func (l *promptContext) refreshCoordinatorSurface(
	ctx context.Context,
	sess *api.Session,
	sessionID, profileID string,
	st *promptLoopTurnState,
) error {
	if !guard.IsCoordinatorProfile(profileID) {
		st.coordinatorFrame = inject.CoordinatorTurnFrame{}
		inject.StampMachine(&st.coordinatorFrame, st.machine)
		st.coordinatorFrameReady = st.machine.Compiled()
		st.turnSurfaceID = ""
		return nil
	}
	st.coordinatorFrame = inject.CoordinatorTurnFrame{}
	st.observePrompt = nil
	if l.Deps.ObservePrompt != nil {
		st.observePrompt = l.Deps.ObservePrompt(ctx, sessionID)
	}
	st.coordinatorFrameReady = true
	if l.Deps.CoordinatorFrame != nil {
		frame, err := l.Deps.CoordinatorFrame.BuildCoordinatorTurnFrame(ctx, sessionID, sess)
		if err != nil {
			return err
		}
		inject.StampMachine(&frame, st.machine)
		st.coordinatorFrame = frame
	} else {
		inject.StampMachine(&st.coordinatorFrame, st.machine)
	}
	if l.Deps.CoordinatorPostureRules != nil && sess.Mode != api.SessionModeAsk {
		paths, err := l.Deps.CoordinatorPostureRules(ctx, sess)
		if err != nil {
			return err
		}
		st.coordinatorFrame.PostureRules = append([]string(nil), paths...)
	}
	rootCount, err := l.projectRootCount(ctx, sess)
	if err != nil {
		return err
	}
	st.coordinatorFrame.ProjectRootCount = rootCount
	if l.Deps.OverlayRootPaths != nil {
		paths, err := l.Deps.OverlayRootPaths(ctx, sess)
		if err != nil {
			return err
		}
		st.coordinatorFrame.OverlayRootPaths = append([]string(nil), paths...)
	}
	profile, _ := l.resolveTurnProfile(ctx, sess, st.history, st.coordinatorFrame)
	l.pinTurnSurface(st, sessionID, profile.SurfaceID)
	return nil
}

func (l *promptContext) pinTurnSurface(st *promptLoopTurnState, sessionID, surfaceID string) {
	st.turnSurfaceID = surfaceID
	st.coordinatorFrame.AnsweringUnderHost = strings.TrimSpace(surfaceID) == toolcontract.SurfaceAwaitHost
	if l.Deps.SetPromptTurnSurface != nil {
		l.Deps.SetPromptTurnSurface(sessionID, surfaceID)
	}
}

func (l *turnNudges) seededWorkerProgress(ctx context.Context, sess *api.Session, workerJobID string) workerprogress.Snapshot {
	if l == nil || sess == nil || !sess.IsWorkerChild() || l.Deps.WorkerJob == nil || strings.TrimSpace(workerJobID) == "" {
		return workerprogress.Snapshot{}
	}
	task, ok := l.Deps.WorkerJob(ctx, workerJobID)
	if !ok {
		return workerprogress.Snapshot{}
	}
	return workerprogress.FromTask(task)
}

func (l *turnNudges) publishWorkerProgress(ctx context.Context, sess *api.Session, workerJobID string, snap workerprogress.Snapshot, checkpoint bool) {
	if l == nil || l.Deps.PublishWorkerProgress == nil || sess == nil || !sess.IsWorkerChild() || strings.TrimSpace(workerJobID) == "" {
		return
	}
	l.Deps.PublishWorkerProgress(ctx, workerJobID, snap, checkpoint)
}

// Context usage stays absent until a model response reports prompt tokens.
func (l *turnNudges) workerContextUsage(ctx context.Context, sess *api.Session, promptTokens int) *api.WorkerContextUsage {
	if promptTokens <= 0 {
		return nil
	}
	usage := &api.WorkerContextUsage{PromptTokens: promptTokens}
	if cc, ok := l.Model.effectiveCompactionConfig(ctx, sess); ok {
		usage.Window = cc.ModelContextWindow
		usage.CompactionThreshold = cc.CompactionTriggerTokens()
	}
	return usage
}

// MessageStreams provides transient projection and exact replay for the prompt loop.
type MessageStreams interface {
	CacheComposing(sessionID, messageID string, sampled int)
	CacheLive(sessionID, messageID, content string, tokens []string, generatingTokens int)
	CacheReplay(messageID, content string, tokens []string)
	Finish(sessionID string)
}

// workerRoundIterations leaves a worker round without an iteration cap: it
// ends at delivery, a blocking question, a stop, a failure or a limit.
const workerRoundIterations = math.MaxInt32

// toollessResponseBound is how many consecutive tool-less responses end a worker round.
func (l *turnNudges) toollessResponseBound() int {
	if bound := l.Deps.WorkerRounds.ToollessResponseBound; bound > 0 {
		return bound
	}
	return spawn.DefaultRoundPolicy().ToollessResponseBound
}

// maybeConsumptionNotice tells the coordinator when a worker round's model
// calls reach the configured threshold or one of its doublings. told is the
// last threshold this run knows to be told, and the result is the new one: a
// notice that failed leaves it, so its threshold stays due. A run that resumes
// a round knows of none, and the recorded notice keeps it from telling twice.
func (l *turnNudges) maybeConsumptionNotice(ctx context.Context, sess *api.Session, workerJobID string, told int64, modelCalls int) int64 {
	if l.Deps.WorkerRoundConsumption == nil || strings.TrimSpace(workerJobID) == "" {
		return told
	}
	base := l.Deps.WorkerRounds.ConsumptionNoticeModelCalls
	if base <= 0 {
		base = spawn.DefaultRoundPolicy().ConsumptionNoticeModelCalls
	}
	threshold := spawn.ReachedThreshold(int64(modelCalls), int64(base))
	if threshold <= told {
		return told
	}
	if err := l.Deps.WorkerRoundConsumption(ctx, sess, workerJobID, modelCalls, threshold); err != nil {
		slog.WarnContext(ctx, "raise worker consumption notice", "worker_job_id", workerJobID, "error", err)
		return told
	}
	return threshold
}
