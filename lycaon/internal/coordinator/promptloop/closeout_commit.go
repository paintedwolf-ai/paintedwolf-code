package promptloop

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/jsonshape"
	"github.com/lycaon/lycaon/internal/limits"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// closeoutRetryState is the current prompt's projection of retained closeout
// recovery. Citation and report-document refusals keep separate attempt counts:
// they spend different budgets.
type closeoutRetryState struct {
	attempt         int
	documentAttempt int
	prevKey         string
	codes           []string
	// noFurtherTurn marks the response being settled as the run's last.
	noFurtherTurn bool
	// admittedEligibility records the eligibility version when citation repair opened
	// so late worker outcomes or generation changes invalidate obsolete repair.
	admittedEligibility *promptresult.EligibilityDisposition
}

type closeoutCommitOutcome struct {
	// Terminal exits retain the complete typed draft.
	drafted   guidance.CloseoutDraft
	committed bool
	retry     bool
	exhausted bool
	// endWithoutAssemble prevents a duplicate assembled report.
	endWithoutAssemble bool
	history            []api.Message
	assistantMsg       api.Message
}

func (l *turnCloseout) maxCitationGroundingRetries() int {
	if l != nil && l.Deps.MaxCloseoutCitationGroundingRetries > 0 {
		return l.Deps.MaxCloseoutCitationGroundingRetries
	}
	return limits.DefaultCitationGroundingRetries
}

func (l *turnCloseout) handleAcceptedCloseoutReport(
	ctx context.Context,
	sess *api.Session,
	sessionID, surfaceID string,
	st *promptLoopTurnState,
	history []api.Message,
	assistantMsg api.Message,
	read guidance.CloseoutRead,
) (closeoutCommitOutcome, error) {
	var out closeoutCommitOutcome
	if l == nil {
		return out, fmt.Errorf("closeout grounding not configured")
	}
	draft := read.Draft
	if current := l.checkReportEligibility(ctx, sess, history, surfaceID, st); current != nil {
		if st != nil {
			if !allowsCloseoutCommit(current) || (st.closeoutRetry.admittedEligibility != nil && st.closeoutRetry.admittedEligibility.StaleAgainst(current)) {
				st.eligibility = current
				return l.invalidateCloseoutRepair(ctx, sessionID, st, history, assistantMsg.ID, current)
			}
			st.eligibility = current
		} else if !allowsCloseoutCommit(current) {
			return l.invalidateCloseoutRepair(ctx, sessionID, st, history, assistantMsg.ID, current)
		}
	}
	if l.Deps.CloseoutStallState != nil && !l.Deps.CloseoutStallState(ctx, sessionID).Active {
		st.closeoutRetry.prevKey = ""
		st.closeoutRetry.codes = nil
	}
	observation, err := l.observeCloseoutReport(ctx, sess, history, surfaceID, read, completionReportBinding(st).PhaseDeliversRunReport, st.requestReach())
	if err != nil {
		return out, err
	}
	if !st.damagedEvidenceReported && len(observation.citations.UnavailableBodyHandles) > 0 {
		st.damagedEvidenceReported = true
		if l.Projection != nil && l.Projection.Deps.Events != nil {
			l.Projection.Deps.Events.PublishGrounding(
				ctx,
				sess.ProjectID,
				sessionID,
				policycode.EvidenceBodyUnavailable.String(),
				strings.Join(observation.citations.UnavailableBodyHandles, ","),
				"",
				false,
			)
		}
	}
	if l.Deps.EvaluateCloseoutBlock == nil {
		return out, fmt.Errorf("closeout OAR not configured")
	}
	decision, err := l.Deps.EvaluateCloseoutBlock(toolreach.WithRequest(ctx, st.requestReach()), sess, observation.facts)
	if err != nil {
		return out, err
	}
	if decision != nil && !decision.Code.IsZero() {
		out, err := l.rejectCloseoutGrounding(ctx, sessionID, st, history, assistantMsg.ID, decision, draft, read.Unread)
		if err != nil {
			return out, err
		}
		if observation.facts.Rejection.RejectObservation == oar.RejectObservationCloseoutNoNewEvidence && decision.Code.String() == guidance.CloseoutNoNewEvidenceCode(surfaceID) {
			out.retry = false
			out.exhausted = false
			out.endWithoutAssemble = true
			st.turnEndedGuidanceReject = true
		}
		return out, nil
	}

	// Missing references are attached from host evidence without another model turn.
	if observation.citations.CitationsRequired || owesReportWithoutEvidence(st, observation.citations.Grounding) {
		code := strings.TrimSpace(observation.citations.Code)
		if code == "" {
			code = guidance.CloseoutCitationsRequiredCode(surfaceID)
		}
		return l.emitAssembledCloseout(ctx, sess, sessionID, surfaceID, draft, []string{code}, st, history)
	}

	return l.commitValidatedCloseoutReport(ctx, sess, sessionID, surfaceID, st, history, assistantMsg, draft, observation)
}

func (l *turnCloseout) commitValidatedCloseoutReport(
	ctx context.Context,
	sess *api.Session,
	sessionID, surfaceID string,
	st *promptLoopTurnState,
	history []api.Message,
	assistantMsg api.Message,
	draft guidance.CloseoutDraft,
	observation closeoutReportObservation,
) (closeoutCommitOutcome, error) {
	var out closeoutCommitOutcome
	presented := strings.TrimSpace(guidance.PresentCloseoutMarkdown(draft, observation.citations.Resolved))
	report := draft.Report()
	if _, _, acceptedArtifacts := guidance.AcceptedDraftReferences(draft, observation.citations.Resolved); len(acceptedArtifacts) > 0 {
		report.ArtifactIDs = acceptedArtifacts
	}
	assistantMsg.Content = presented
	assistantMsg.Grounding = observation.citations.Grounding
	assistantMsg.Kind = api.MessageKindCompletionReport
	binding := completionReportBinding(st)
	assistantMsg.WorkflowRunID = binding.RunID
	assistantMsg.CompletionReport = completionReportMeta(surfaceID, binding, report)
	if l.Deps.VerificationSummary != nil {
		assistantMsg.CompletionReport.VerificationSummary = l.Deps.VerificationSummary(ctx, sess, history)
	}
	report = guidance.BindCloseoutPresentArtifacts(report, history)
	if len(report.ArtifactIDs) > 0 {
		assistantMsg.ArtifactIDs = append([]string(nil), report.ArtifactIDs...)
	}
	for i := range history {
		if history[i].ID == assistantMsg.ID {
			history[i].Content = presented
			history[i].Grounding = assistantMsg.Grounding
			history[i].ArtifactIDs = append([]string(nil), assistantMsg.ArtifactIDs...)
			history[i].CompletionReport = assistantMsg.CompletionReport
			break
		}
	}
	var admittedForCommit *promptresult.EligibilityDisposition
	if rechecked := l.checkReportEligibility(ctx, sess, history, surfaceID, st); rechecked != nil {
		if st != nil {
			if !allowsCloseoutCommit(rechecked) || (st.eligibility != nil && st.eligibility.StaleAgainst(rechecked)) {
				st.eligibility = rechecked
				return l.invalidateCloseoutRepair(ctx, sessionID, st, history, assistantMsg.ID, rechecked)
			}
			st.eligibility = rechecked
		} else if !allowsCloseoutCommit(rechecked) {
			return l.invalidateCloseoutRepair(ctx, sessionID, st, history, assistantMsg.ID, rechecked)
		}
		admittedForCommit = rechecked
	}
	if st != nil && !toolreach.FromContext(ctx).Known() {
		ctx = toolreach.WithRequest(ctx, st.requestReach())
	}
	beforePromote := func(promoteCtx context.Context) error {
		latest := l.checkReportEligibility(promoteCtx, sess, history, surfaceID, st)
		if latest == nil {
			return nil
		}
		if !allowsCloseoutCommit(latest) || (admittedForCommit != nil && admittedForCommit.StaleAgainst(latest)) {
			if st != nil {
				st.eligibility = latest
			}
			return errEligibilityChangedAtPromotion
		}
		if st != nil {
			st.eligibility = latest
		}
		return nil
	}
	var promoGuard *store.PromotionVersionGuard
	if admittedForCommit != nil {
		promoGuard = &store.PromotionVersionGuard{
			WorkerGeneration: admittedForCommit.WorkerGeneration,
			ProgressVersion:  admittedForCommit.ProgressVersion,
			ProgressRootID:   sessionID,
		}
	}
	barrierMode := promptresult.CompletionBarrierOrdinary
	if admittedForCommit.AllowsBlockedReport() {
		barrierMode = promptresult.CompletionBarrierBlockedReport
	}
	committed, err := l.Projection.commitGuardedAssistantTurnWithCheck(ctx, sess, sessionID, history, surfaceID, assistantMsg, barrierMode, beforePromote, promoGuard)
	if errors.Is(err, errEligibilityChangedAtPromotion) || errors.Is(err, store.ErrStalePromotionVersion) {
		if errors.Is(err, store.ErrStalePromotionVersion) {
			if latest := l.checkReportEligibility(ctx, sess, history, surfaceID, st); latest != nil && st != nil {
				st.eligibility = latest
			}
		}
		var current *promptresult.EligibilityDisposition
		if st != nil {
			current = st.eligibility
		}
		return l.invalidateCloseoutRepair(ctx, sessionID, st, history, assistantMsg.ID, current)
	}
	if err != nil {
		return out, err
	}
	for i := range history {
		if history[i].ID == assistantMsg.ID {
			history[i] = committed
			break
		}
	}
	st.closeCoordinatorDraftSlot(committed.ID)
	l.completeCloseout(ctx, sessionID, st)
	if committed.Grounding != nil && committed.Grounding.Traced {
		l.maybeNotifyGroundedSynthesisAccepted(ctx, sess, sessionID, surfaceID, workersIdleForSynthesis(l.Context, ctx, sess))
	}
	out.committed = true
	out.history = history
	out.assistantMsg = committed
	return out, nil
}

// owesReportWithoutEvidence is a reply that had nothing to cite, in a phase only a
// report can complete. It would otherwise end the turn with the gate open and nothing
// left to wake the coordinator.
func owesReportWithoutEvidence(st *promptLoopTurnState, grounding *api.CitationGrounding) bool {
	return grounding != nil && grounding.EvidenceOptional && completionReportBinding(st).PhaseOwesReport
}

func (l *turnCloseout) rejectCloseoutGrounding(
	ctx context.Context,
	sessionID string,
	st *promptLoopTurnState,
	history []api.Message,
	assistantMessageID string,
	decision *oar.Decision,
	draft guidance.CloseoutDraft,
	unread []jsonshape.Issue,
) (closeoutCommitOutcome, error) {
	out := closeoutCommitOutcome{drafted: draft}
	code, hintData := decision.Code, decision.Data
	if c := strings.TrimSpace(code.String()); c != "" {
		st.closeoutRetry.codes = append(st.closeoutRetry.codes, c)
	}
	retryEligible := l.Deps.HintConfig != nil && l.Deps.HintConfig.IsInSessionRetry(code.String())
	key := guidance.GroundingOffenderKey(code.String(), hintData)
	stuck := key != "" && key == st.closeoutRetry.prevKey && !guidance.GroundingRetryBypassesStuckDetection(code.String())
	budget := l.closeoutRetryBudget(ctx, sessionID, st, code.String(), draft)
	// Retries retain their count and report across runs.
	if l.Deps.NoteCloseoutGroundingReject != nil {
		l.Deps.NoteCloseoutGroundingReject(ctx, sessionID, code.String(), key, draft, unread)
	}
	exhausted := !retryEligible || stuck || budget.exhausted() || st.closeoutRetry.noFurtherTurn
	renderDecision := *decision
	renderDecision.Data = budget.hintData(hintData, unread)
	renderDecision.Data = maps.Clone(renderDecision.Data)
	if renderDecision.Data == nil {
		renderDecision.Data = map[string]any{}
	}
	// The repair turn offers the closed turn's tools unless that was the final
	// turn, so repair copy may name them.
	renderDecision.Data["resume_work_allowed"] = !st.proseFinish && len(st.offeredToolNames) > 0
	decision = &renderDecision
	nudge, err := guard.FormatCloseoutGroundingReject(
		ctx,
		l.Deps.RejectFmt,
		l.hostKickRenderer(ctx, st),
		anchor.InformRenderFor(ctx, budget.kick, anchor.MatchContext{Surface: "coordinator", SessionID: sessionID}),
		budget.attempt,
		budget.displayMax(),
		decision,
		draft.Synthesis,
	)
	if err != nil {
		return out, err
	}
	history, err = l.Tools.retractRejectedAssistantTurn(ctx, sessionID, history, assistantMessageID, closeoutDraftSlotID(st, assistantMessageID), guidance.NewRefusal(code, nudge))
	if err != nil {
		return out, err
	}
	history, err = l.Nudges.appendHostNudge(ctx, sessionID, history, HostNudge{
		DraftID: closeoutDraftSlotID(st, assistantMessageID), Content: nudge, SignalID: string(budget.kick),
	}, api.MessageKindCoordinatorGuidance, st)
	if err != nil {
		return out, err
	}
	st.closeoutRetry.prevKey = key
	st.lastAssistantID = ""
	st.lastAssistantContent = ""
	if exhausted {
		st.turnEndedGuidanceReject = true
		out.exhausted = true
		out.history = history
		return out, nil
	}
	if st != nil && st.eligibility != nil {
		st.closeoutRetry.admittedEligibility = st.eligibility
	}
	out.retry = true
	out.history = history
	return out, nil
}

func allowsCloseoutCommit(disp *promptresult.EligibilityDisposition) bool {
	return disp.AllowsOrdinaryCompletion() || disp.AllowsBlockedReport()
}

func (l *turnCloseout) checkReportEligibility(
	ctx context.Context,
	sess *api.Session,
	history []api.Message,
	surfaceID string,
	st *promptLoopTurnState,
) *promptresult.EligibilityDisposition {
	if l == nil || l.Deps.CheckReportEligibility == nil || sess == nil || sess.IsWorkerChild() {
		return nil
	}
	var turnTools []string
	if st != nil {
		turnTools = st.turnTools
		if !toolreach.FromContext(ctx).Known() {
			ctx = toolreach.WithRequest(ctx, st.requestReach())
		}
	}
	return l.Deps.CheckReportEligibility(ctx, sess, history, surfaceID, turnTools)
}

// invalidateCloseoutRepair retires obsolete citation repair directives when
// report eligibility fails or the observed reading generation changed, keeping
// useful evidence and returning the coordinator to work.
func (l *turnCloseout) invalidateCloseoutRepair(
	ctx context.Context,
	sessionID string,
	st *promptLoopTurnState,
	history []api.Message,
	assistantMessageID string,
	current *promptresult.EligibilityDisposition,
) (closeoutCommitOutcome, error) {
	l.resumeWork(ctx, sessionID, st)
	if st != nil {
		st.closeoutRetry.admittedEligibility = nil
		st.lastAssistantID = ""
		st.lastAssistantContent = ""
	}
	// An answer that may be given but is withdrawn was written about an older state.
	remedyCode, facts := policycode.CoordinatorHostTurnRequiresWait, map[string]any{"closeout_state_changed": true}
	if current != nil && l.Tools != nil {
		if raw := strings.TrimSpace(current.RemedyCode); raw != "" {
			if resolved := l.Tools.storedCode(ctx, sessionID, raw); !resolved.IsZero() {
				remedyCode, facts = resolved, current.RefusalFacts
			}
		}
	}
	if assistantMessageID != "" {
		if l.Tools != nil && l.Projection != nil && l.Projection.Deps.AppendDraftVersion != nil {
			refusal := l.Tools.toolReject(ctx, remedyCode, facts)
			var err error
			history, err = l.Tools.retractRejectedAssistantTurn(ctx, sessionID, history, assistantMessageID, closeoutDraftSlotID(st, assistantMessageID), refusal)
			if err != nil {
				return closeoutCommitOutcome{}, err
			}
		} else {
			for i := len(history) - 1; i >= 0; i-- {
				if history[i].ID == assistantMessageID {
					history = append(append([]api.Message(nil), history[:i]...), history[i+1:]...)
					break
				}
			}
		}
	}
	return closeoutCommitOutcome{retry: true, history: history}, nil
}

// Rendering failures retain the host marker for the requested kick.
func (l *turnCloseout) hostKickRenderer(ctx context.Context, st *promptLoopTurnState) guard.HostKickRenderer {
	if l == nil || l.Deps.RenderRepairKick == nil {
		return nil
	}
	render := l.Deps.RenderRepairKick
	reader := turnReader(st)
	return func(kickID string, data map[string]any) string {
		if !reader.Valid() {
			slog.WarnContext(ctx, "closeout kick has no request reader", "kick", kickID)
			return guard.HostKickMarker(kickID)
		}
		kick, err := render(ctx, reader, kickID, data)
		if err != nil || strings.TrimSpace(kick) == "" {
			slog.WarnContext(ctx, "closeout kick render", "kick", kickID, "error", err)
			return guard.HostKickMarker(kickID)
		}
		return strings.TrimSpace(kick)
	}
}

// turnReader is the Reader of the turn's last request.
func turnReader(st *promptLoopTurnState) prompts.Reader {
	if st == nil {
		return prompts.Reader{}
	}
	return st.reader
}

func closeoutDraftSlotID(st *promptLoopTurnState, assistantMessageID string) string {
	if st != nil && st.usesCoordinatorDraftSlot(assistantMessageID) {
		return st.draftSlotID
	}
	return ""
}

func closeoutHasCitationIssues(gc *oar.GuardContext) bool {
	if gc == nil {
		return false
	}
	return gc.Rejection.RejectObservation == toolrejection.RejectObservationCitationsRequired || len(gc.Grounding.UnobservedCitedHandles) > 0 || len(gc.Grounding.UnobservedCitedURLs) > 0 || gc.Grounding.CitationUnverifiable
}

func (l *turnCloseout) completeCloseout(ctx context.Context, sessionID string, st *promptLoopTurnState) {
	if st != nil {
		st.closeoutRetry = closeoutRetryState{}
	}
	if l.Deps.ClearCloseoutStall != nil {
		l.Deps.ClearCloseoutStall(ctx, sessionID)
	}
	if l.Deps.AnswerCommitted != nil {
		l.Deps.AnswerCommitted(sessionID)
	}
}
