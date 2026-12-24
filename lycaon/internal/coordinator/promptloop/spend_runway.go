package promptloop

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerhttp"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// SpendRunway reports proximity to the session spend ceiling.
type SpendRunway struct {
	Low        bool
	CeilingUSD float64
}

// SpendCeilingCheck reports a warning or permission for one final tool round.
type SpendCeilingCheck struct {
	Runway   SpendRunway
	SoftStop bool
}

// SpendRunwayNudge renders the first spend warning.
type SpendRunwayNudge func(ctx context.Context, sess *api.Session, reader prompts.Reader, ceilingUSD float64) HostNudge

// SpendSoftStopNudge renders instructions for the final tool round.
type SpendSoftStopNudge func(ctx context.Context, sess *api.Session, reader prompts.Reader) HostNudge

// spendCeilingDecision selects a warning, final tool round, or completed closeout.
type spendCeilingDecision struct {
	Runway   SpendRunway
	WindDown HostNudge
	Finished *PromptRunResult
}

// A spent coordinator may receive one final tool round before closeout; a
// worker round is fenced with no further model call.
func (l *turnNudges) applySpendCeiling(
	ctx context.Context,
	sess *api.Session,
	sessionID, profileID, userPrompt string,
	maxIter int,
	in PromptRunInput,
	st *promptLoopTurnState,
) (spendCeilingDecision, error) {
	var out spendCeilingDecision
	if l == nil || l.Deps.CheckSpendCeiling == nil {
		return out, nil
	}
	check, err := l.Deps.CheckSpendCeiling(ctx, sessionID, sess)
	if err == nil {
		out.Runway = check.Runway
		return out, nil
	}
	if !l.spendCeilingReached(err) {
		return out, err
	}
	if sess != nil && sess.IsWorkerChild() {
		st.turnEndedGuidanceReject = true
		out.Finished = &PromptRunResult{
			TurnTools:            st.turnTools,
			Reach:                st.requestReach(),
			TasksDispatchedCount: st.tasksDispatchedCount,
			Outcome:              promptresult.OutcomeSpendLimit,
		}
		return out, nil
	}
	if strings.TrimSpace(st.lastAssistantID) == "" {
		return out, err
	}
	if sess != nil && !st.spendSoftStopGranted && check.SoftStop && l.Deps.SpendSoftStopNudge != nil {
		out.WindDown = l.Deps.SpendSoftStopNudge(ctx, sess, turnReader(st))
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if !out.WindDown.Empty() {
			st.spendSoftStopGranted = true
			return out, nil
		}
	}
	closedHistory, aid, content, cerr := l.Closeout.runEarlyTurnCloseout(
		ctx, sess, sessionID, profileID, userPrompt, st.history, maxIter,
		TurnCloseoutSpendCeiling, "", false, in, st,
	)
	if cerr != nil {
		return out, cerr
	}
	if aid == "" {
		return out, err
	}
	st.history = closedHistory
	out.Finished = &PromptRunResult{
		LastAssistantID:      aid,
		LastOutputID:         st.output.id,
		LastAssistantContent: content,
		TurnTools:            st.turnTools,
		Reach:                st.requestReach(),
		TasksDispatchedCount: st.tasksDispatchedCount,
	}
	return out, nil
}

// windDownWithholds names the tools the spend wind-down round withholds:
// every tool that starts or resumes a worker.
func windDownWithholds(tool string) bool {
	return guidance.StartsWorkerRound(tool) || toolcontract.IsClass(tool, toolcontract.ClassResumesWorker)
}

func filterSpendSoftStopToolCalls(calls []api.ToolCall) []api.ToolCall {
	if len(calls) == 0 {
		return calls
	}
	out := make([]api.ToolCall, 0, len(calls))
	for _, call := range calls {
		if windDownWithholds(call.Name) {
			continue
		}
		out = append(out, call)
	}
	return out
}

func filterSpendSoftStopToolMetas(metas []tools.ToolMeta, selection modelcall.ToolSelection) []tools.ToolMeta {
	if len(metas) == 0 {
		return metas
	}
	out := make([]tools.ToolMeta, 0, len(metas))
	for _, meta := range metas {
		if windDownWithholds(meta.Name) {
			selection.Withhold(meta.Name, modelcall.ToolSpend)
			continue
		}
		out = append(out, meta)
	}
	return out
}

func (l *turnNudges) maybeSpendRunwayNudge(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	history []api.Message,
	runway SpendRunway,
	st *promptLoopTurnState,
) ([]api.Message, error) {
	if l == nil || l.Deps.SpendRunwayNudge == nil || sess == nil {
		return history, nil
	}
	if !runway.Low {
		return history, nil
	}
	nudge := l.Deps.SpendRunwayNudge(ctx, sess, turnReader(st), runway.CeilingUSD)
	if nudge.Empty() {
		return history, nil
	}
	return l.appendHostNudge(ctx, sessionID, history, nudge, "", st)
}

func (l *turnNudges) spendCeilingReached(err error) bool {
	if err == nil {
		return false
	}
	if l != nil && l.Deps.IsSpendCeiling != nil {
		return l.Deps.IsSpendCeiling(err)
	}
	return false
}

func (l *modelTurn) voidCostReceipt(ctx context.Context, callID string) {
	ledger, ok := l.Deps.Cost.(cost.CallLedger)
	if !ok || strings.TrimSpace(callID) == "" {
		return
	}
	if err := ledger.VoidCall(ctx, callID); err != nil {
		slog.WarnContext(ctx, "void llm call receipt", "call_id", callID, "error", err)
	}
}

func (l *modelTurn) markCostReceiptUnknown(ctx context.Context, callID string) {
	ledger, ok := l.Deps.Cost.(cost.CallLedger)
	if !ok || strings.TrimSpace(callID) == "" {
		return
	}
	if err := ledger.MarkCallUnknown(ctx, callID); err != nil {
		slog.WarnContext(ctx, "mark uncertain llm call unknown", "call_id", callID, "error", err)
	}
}

// classifyTerminalLLMCause derives the structured terminal cause and delivery
// uncertainty from host errors and the logical call's delivery budget.
func classifyTerminalLLMCause(err error, budget *providerretry.DeliveryBudget) (api.LLMCallTerminalCause, bool) {
	uncertain := budget != nil && budget.HasUnansweredWrite()
	if err == nil {
		if uncertain {
			return api.LLMCallTerminalCauseUncertainDelivery, true
		}
		return api.LLMCallTerminalCauseProviderError, false
	}
	if errors.Is(err, context.Canceled) {
		return api.LLMCallTerminalCauseCanceled, uncertain
	}
	if silent, ok := failure.AsProviderSilent(err); ok {
		if silent.Uncertain() {
			uncertain = true
		}
		if errors.Is(silent.Cause, providerhttp.ErrResponseHeaderTimeout) {
			return api.LLMCallTerminalCauseResponseHeaderTimeout, uncertain
		}
		if uncertain {
			return api.LLMCallTerminalCauseUncertainDelivery, true
		}
		return api.LLMCallTerminalCauseProviderError, false
	}
	if _, ok := failure.AsProviderOverloaded(err); ok {
		return api.LLMCallTerminalCauseCapacityExhausted, uncertain
	}
	if uncertain {
		return api.LLMCallTerminalCauseUncertainDelivery, true
	}
	return api.LLMCallTerminalCauseProviderError, false
}

// publishLLMCallError reports a failed coordinator call, even after cancellation.
func (l *modelTurn) publishLLMCallError(
	ctx context.Context,
	sess *api.Session,
	sessionID, callID, providerID, model string,
	startedAt time.Time,
	budget *providerretry.DeliveryBudget,
	causeErr error,
	loop *api.CoordinatorLoopProgress,
) {
	if l.Projection.Deps.Events == nil {
		return
	}
	started := startedAt.UTC()
	effectiveErr := causeErr
	if !errors.Is(effectiveErr, context.Canceled) && errors.Is(ctx.Err(), context.Canceled) {
		effectiveErr = context.Canceled
	}
	cause, uncertain := classifyTerminalLLMCause(effectiveErr, budget)
	writes := 0
	if budget != nil {
		writes = budget.Writes()
	}
	l.Projection.Deps.Events.PublishLLM(context.WithoutCancel(ctx), sessionProjectKey(sess), sessionID, api.LLMCallEvent{
		CallID:            callID,
		Provider:          providerID,
		Model:             model,
		Status:            api.LLMCallStatusError,
		StartedAt:         &started,
		Writes:            writes,
		TerminalCause:     cause,
		UncertainDelivery: uncertain,
		CoordinatorLoop:   loop,
	})
}

// publishLLMCallOK reports a completed coordinator call.
func (l *modelTurn) publishLLMCallOK(
	ctx context.Context,
	sess *api.Session,
	sessionID, callID, providerID, model string,
	startedAt time.Time,
	writes int,
	usage modelcall.TokenUsage,
	loop *api.CoordinatorLoopProgress,
) {
	if l.Projection.Deps.Events == nil {
		return
	}
	var contextWindow, compactionThreshold int
	if cc, ok := l.effectiveCompactionConfig(ctx, sess); ok {
		contextWindow = cc.ModelContextWindow
		compactionThreshold = cc.CompactionTriggerTokens()
	}
	started := startedAt.UTC()
	l.Projection.Deps.Events.PublishLLM(ctx, sessionProjectKey(sess), sessionID, api.LLMCallEvent{
		CallID:        callID,
		Provider:      providerID,
		Model:         model,
		Status:        api.LLMCallStatusOK,
		StartedAt:     &started,
		Writes:        writes,
		TerminalCause: api.LLMCallTerminalCauseOK,
		Tokens: api.LLMTokenCounts{
			Prompt:              usage.PromptTokens,
			Completion:          usage.CompletionTokens,
			Total:               usage.PromptTokens + usage.CompletionTokens,
			ContextWindow:       contextWindow,
			CompactionThreshold: compactionThreshold,
		},
		CoordinatorLoop: loop,
	})
}

func (l *modelTurn) resolveUsageMeta(sess *api.Session, completion *modelcall.Completion) (providerID, model string) {
	if completion != nil && completion.ProviderID != "" {
		return completion.ProviderID, completion.Model
	}
	if l.Deps.LLMService != nil && l.Deps.LLMService.Registry != nil && l.Deps.LLMService.Router != nil {
		ctx := context.Background()
		roots, err := l.Context.overlayRootPaths(ctx, sess)
		if err != nil {
			return "", ""
		}
		router := l.Deps.LLMService.Router.WithOverlayRoots(roots)
		sel, err := router.ResolveSession(ctx, sess)
		if err == nil && sel != nil {
			return sel.ProviderID, sel.Model
		}
	}
	return "", ""
}

// recordUsage records reported or host-measured usage.
func (l *modelTurn) recordUsage(
	ctx context.Context, sess *api.Session, callID, providerID, model string,
	req modelcall.CompletionRequest, completion *modelcall.Completion,
) error {
	if l.Deps.Cost == nil {
		return nil
	}
	var usage modelcall.TokenUsage
	source := cost.UsageFromProvider
	switch {
	case completion != nil && completion.Usage.Reported():
		usage = completion.Usage
	case modelcall.CompletionHasPayload(completion):
		usage, source = llm.MeasureUsage(req, completion), cost.UsageFromHost
	default:
		if ledger, ok := l.Deps.Cost.(cost.CallLedger); ok {
			return ledger.MarkCallUnknown(ctx, callID)
		}
		return nil
	}
	sessionID := sess.ID
	est, err := l.Deps.Cost.Estimate(ctx, providerID, model, cost.TokenUsage{
		PromptTokens:               usage.PromptTokens,
		CompletionTokens:           usage.CompletionTokens,
		CacheReadInputTokens:       usage.CacheReadInputTokens,
		CacheCreationInputTokens:   usage.CacheCreationInputTokens,
		CacheCreation1HInputTokens: usage.CacheCreation1HInputTokens,
	})
	if err != nil {
		slog.WarnContext(ctx, "estimate llm call cost", "call_id", callID, "error", err)
		est = cost.CostEstimate{Currency: "USD", Unpriced: true}
	}
	if usage.Incomplete {
		source = cost.UsageFromProviderPartial
	}
	estimated, cacheSavings, err := est.NanoUSD()
	if err != nil {
		return err
	}
	if err := l.Deps.Cost.RecordUsage(ctx, cost.UsageEvent{
		ID:                         callID,
		SessionID:                  sessionID,
		ParentSessionID:            strings.TrimSpace(sess.ParentSessionID),
		ProjectID:                  sess.ProjectID,
		ProviderID:                 providerID,
		Model:                      model,
		PromptTokens:               usage.PromptTokens,
		CompletionTokens:           usage.CompletionTokens,
		CacheReadInputTokens:       usage.CacheReadInputTokens,
		CacheCreationInputTokens:   usage.CacheCreationInputTokens,
		CacheCreation1HInputTokens: usage.CacheCreation1HInputTokens,
		EstimatedNanoUSD:           estimated,
		Unpriced:                   est.Unpriced,
		UnpricedTokens:             est.UnpricedTokens,
		RateSnapshot:               est.RateSnapshot,
		CacheSavingsNanoUSD:        cacheSavings,
		UnpricedCacheTokens:        est.UnpricedCacheTokens,
		PricingSource:              est.PricingSource,
		PricedAsOf:                 est.PricedAsOf,
		Caller:                     promptLoopUsageCaller(sess),
		UsageSource:                source,
	}); err != nil {
		return err
	}
	if l.Projection.Deps.Events != nil {
		// Worker usage updates the root session rollup.
		scopeID := l.costRollupScopeID(ctx, sess)
		if summary, err := l.Deps.Cost.Summary(ctx, api.CostScopeSession, scopeID, ""); err == nil {
			l.Projection.Deps.Events.PublishCost(ctx, sessionProjectKey(sess), scopeID, cost.CostEventFromSummary(summary))
		}
	}
	return nil
}

// costRollupScopeID returns the top-level session.
func (l *modelTurn) costRollupScopeID(ctx context.Context, sess *api.Session) string {
	if strings.TrimSpace(sess.ParentSessionID) == "" {
		return sess.ID
	}
	if l.Context.Deps.RootSessionID != nil {
		if root := strings.TrimSpace(l.Context.Deps.RootSessionID(ctx, sess.ID)); root != "" {
			return root
		}
	}
	return strings.TrimSpace(sess.ParentSessionID)
}

// recordAbandonedTurnUsage preserves observable usage after failure.
func (l *modelTurn) recordAbandonedTurnUsage(
	ctx context.Context, sess *api.Session, callID, providerID, model string,
	req modelcall.CompletionRequest, completion *modelcall.Completion,
) {
	ctx = context.WithoutCancel(ctx)
	if err := l.recordUsage(ctx, sess, callID, providerID, model, req, completion); err != nil {
		slog.WarnContext(ctx, "cost usage for abandoned turn not recorded",
			"session_id", sess.ID, "provider", providerID, "model", model, "error", err)
	}
}

func promptLoopUsageCaller(sess *api.Session) string {
	if strings.TrimSpace(sess.ParentSessionID) != "" {
		return cost.CallerWorker
	}
	return cost.CallerCoordinator
}
