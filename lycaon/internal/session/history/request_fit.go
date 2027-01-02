package history

import (
	"context"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/session/promptassembly"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

type RequestBudgets interface {
	RequestBudget(context.Context, string, modelcall.CompletionRequest) modelcall.RequestBudget
}

// requestReach is what the request's reader can call: the tools the request
// carries, running the programs its turn froze.
func requestReach(ctx context.Context, req modelcall.CompletionRequest) toolreach.Request {
	if req.ToolUse == modelcall.ToolUseForbidden || len(req.Tools) == 0 {
		return toolreach.Offered(nil)
	}
	offered := make([]string, 0, len(req.Tools))
	schemas := make(map[string]map[string]any, len(req.Tools))
	for _, meta := range req.Tools {
		if meta.Name == "" {
			continue
		}
		offered = append(offered, meta.Name)
		if meta.ArgsSchema != nil {
			schemas[meta.Name] = meta.ArgsSchema
		}
	}
	return toolreach.FromContext(ctx).Offering(offered, schemas)
}

// FitRequest reserves the live frame before allocating history and output, and
// reports where fitted history starts so prefix reuse can be attributed.
func (m *Service) FitRequest(ctx context.Context, sess *api.Session, history []api.Message, req modelcall.CompletionRequest, budgets RequestBudgets, policies RequestPolicies) (fittedReq modelcall.CompletionRequest, retErr error) {
	ctx, span := observability.BeginBlockingPhase(ctx, observability.PhaseHistoryFitRequest, observability.PhaseOwner{}, nil)
	defer func() { span.End(retErr) }()
	return m.fitRequestRun(ctx, sess, history, req, budgets, policies, false)
}

// PreviewFitRequest checks whether a candidate request fits the budget using the
// same fitting rules as FitRequest without mutating cutoffs, session state, or
// deferring policy frames.
func (m *Service) PreviewFitRequest(ctx context.Context, sess *api.Session, history []api.Message, req modelcall.CompletionRequest, budgets RequestBudgets) error {
	_, err := m.fitRequestRun(ctx, sess, history, req, budgets, nil, true)
	return err
}

func (m *Service) fitRequestRun(ctx context.Context, sess *api.Session, history []api.Message, req modelcall.CompletionRequest, budgets RequestBudgets, policies RequestPolicies, preview bool) (modelcall.CompletionRequest, error) {
	ctx = toolreach.WithRequest(ctx, requestReach(ctx, req))
	callerProjected := requestHasProjectedTranscript(req.Messages)
	history, req, err := prepareRequestHistory(ctx, m, sess, history, req)
	if err != nil {
		return req, err
	}
	fitted, build, err := m.fitRequest(ctx, sess, history, req, budgets, policies, preview)
	if err == nil {
		err = validateRequestIntent(history, fitted.Messages)
	}
	if !preview && m != nil && sess != nil {
		m.refusals.retryFitted(sess.ID)
	}
	if !preview && err == nil && m != nil && sess != nil {
		provenanceMessages := fitted.Messages
		if callerProjected {
			provenanceMessages = transcript.Project(fitted.Messages)
		}
		historyState := buildHistoryCutState(*build, history, provenanceMessages, m.cutoffs.consumeRebuilt(sess.ID))
		facts := historyState.Facts()
		fitted.Debug.HistoryCut = facts
		attachFittedProvenance(&fitted, sess.ID, provenanceMessages, facts, historyState, nil)
	}
	return fitted, err
}

func requestHasProjectedTranscript(messages []api.Message) bool {
	hasProjected := false
	hasNotice := false
	for _, msg := range messages {
		if msg.RequestAssembly.ModelProjected {
			hasProjected = true
		}
		if transcript.HasAuthorityNotice(msg) {
			hasNotice = true
		}
		if hasProjected && hasNotice {
			return true
		}
	}
	return false
}

func (m *Service) prepareRequestBuild(
	ctx context.Context,
	sess *api.Session,
	cfg compaction.CompactionConfig,
	canonicalSource []api.Message,
	preview bool,
) ([]api.Message, *requestBuild, func([]api.Message)) {
	rawView := m.requestView(ctx, sess)
	appliedView := m.applyViewForRequest(ctx, sess, canonicalSource, rawView, preview)
	view := appliedView.view
	// A view keeps stored rows; they return in the form earlier requests sent.
	projected := api.ProviderHistoryForm(messageview.PreserveRequestIntent(appliedView.messages, canonicalSource))
	key := m.cutoffKey(ctx, sess, cfg, view)
	build := &requestBuild{
		view:            view,
		key:             key,
		authority:       m.renderingAuthorityKey(ctx, sess, cfg),
		tail:            appliedView.tail,
		tailDim:         appliedView.tailDim,
		work:            appliedView.work,
		workDim:         appliedView.workDim,
		shortenedOrds:   appliedView.shortenedOrds,
		canonicalSource: canonicalSource,
	}
	if build.tail.ord == 0 && m != nil && sess != nil {
		build.tail, build.tailDim = m.cutoffs.peekTailMark(key, sess.ID, canonicalSource)
	}
	note := func(rows []api.Message) {
		if !preview && m != nil && sess != nil {
			fitMark, bodies := m.cutoffs.noteFitMark(key, sess.ID, canonicalSource, rows)
			if bodies > build.bodies {
				build.bodies = bodies
			}
			if fitMark.ord > build.fit.ord {
				build.fit = fitMark
				if build.fit.ord > build.work.ord {
					build.work = build.fit
				}
			}
		}
	}
	return projected, build, note
}

func (m *Service) fitRequest(ctx context.Context, sess *api.Session, history []api.Message, req modelcall.CompletionRequest, budgets RequestBudgets, policies RequestPolicies, preview bool) (modelcall.CompletionRequest, *requestBuild, error) {
	origReq := req
	var policyGroups [][]api.Message
	if !preview && policies != nil {
		policyGroups = policies.PolicyMessageGroups(req.Messages)
	}
	cfg, err := m.compactionConfig(ctx, sess)
	if err != nil {
		return modelcall.CompletionRequest{}, nil, err
	}
	provider, model := m.Model(ctx, sess)
	if model != "" {
		req.Model = model
	} else {
		model = req.Model
	}
	projection := projectRequest(req.Messages, history)
	projected, build, note := m.prepareRequestBuild(ctx, sess, cfg, projection.history, preview)
	key := build.key
	view := build.view
	projected, omission, fitMark, bodies, err := m.applyFitCut(ctx, sess, key, view, projected, history, cfg, preview)
	if err != nil {
		return req, build, err
	}
	build.fit = fitMark
	build.bodies = bodies
	if build.fit.ord > build.work.ord {
		build.work = build.fit
	}
	req.Messages = projection.replace(projected)
	projection = projectRequest(req.Messages, projected)
	refused := m.refused(ctx, sess)
	measure := func(candidate modelcall.CompletionRequest) modelcall.RequestBudget {
		budget := modelcall.RequestBudget{Window: cfg.ModelContextWindow, Input: modelcall.EstimateRequestInput(candidate), Output: modelcall.OrchestrationMaxTokens, Headroom: min(1024, max(0, cfg.ModelContextWindow/8))}
		if budgets != nil {
			measureCtx, measureSpan := observability.BeginBlockingPhase(ctx, observability.PhaseHistoryBudgetMeasure, observability.PhaseOwner{}, nil)
			budget = budgets.RequestBudget(measureCtx, provider, candidate)
			measureSpan.End(budget.Err)
		}
		if budget.Err != nil {
			return budget
		}
		if calibration := m.Calibration(ctx, sess); !budget.Exact && calibration.Calibrated() {
			tools := modelcall.EstimateRequestInput(modelcall.CompletionRequest{Tools: candidate.Tools})
			transcript := compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(candidate.Messages))
			calibration.TranscriptEstimate += tools
			observed := calibration.ProjectBilled(transcript+tools, 0)
			// Composition changes need room beyond the last observed ratio.
			budget.Input = max(budget.Input, observed+(observed+9)/10)
		}
		if budget.Window <= 0 || refused.window > 0 && refused.window < budget.Window {
			budget.Window = cfg.ModelContextWindow
			budget.Headroom = min(budget.Headroom, max(0, budget.Window/8))
		}
		return budget
	}
	budget := measure(req)
	if budget.Err != nil {
		return req, build, budget.Err
	}
	hard := cfg.HardCeilingTokens
	if refused.retryInput > 0 && (hard <= 0 || refused.retryInput < hard) {
		hard = refused.retryInput
	}
	if budget.Window <= 0 || (hard <= 0 || budget.Input <= hard) && budget.Input+budget.Output+budget.Headroom <= budget.Window {
		return req, build, nil
	}
	reserve := req.MaxTokens
	if reserve <= 0 {
		reserve = max(128, min(4096, budget.Window/8))
		if budget.Output > 0 {
			reserve = min(reserve, budget.Output)
		}
		reserve = max(reserve, budget.MinimumOutput)
	}
	frame := req
	frame.Messages = projection.frame
	frameBudget := measure(frame)
	if frameBudget.Err != nil {
		return req, build, frameBudget.Err
	}
	inputLimit := requestInputLimit(hard, frameBudget.Input)
	ceiling := min(inputLimit, budget.Window-budget.Headroom-reserve)
	if req.MaxTokens <= 0 && budget.Input <= ceiling {
		req.MaxTokens = budget.Window - budget.Headroom - budget.Input
		return req, build, nil
	}
	if req.MaxTokens <= 0 {
		if availableAfterFrame := budget.Window - budget.Headroom - frameBudget.Input; availableAfterFrame > max(128, budget.MinimumOutput) {
			reserve = max(max(128, budget.MinimumOutput), min(reserve, availableAfterFrame/4))
			ceiling = min(inputLimit, budget.Window-budget.Headroom-reserve)
		}
		if budget.Input <= ceiling {
			req.MaxTokens = budget.Window - budget.Headroom - budget.Input
			return req, build, nil
		}
	}
	if !preview {
		promoted, ok, adoptErr := m.enrichment.adopt(ctx, m.compactionStore, sess, enrichmentBoundaryNecessaryCut)
		if adoptErr != nil {
			return req, build, adoptErr
		}
		if ok && promoted != nil {
			// Recompute projected history, omission, and budget coherently from the promoted view.
			return m.fitRequest(ctx, sess, history, origReq, budgets, policies, preview)
		}
	}
	fullHistory := compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(projection.history))
	capacity := max(1, (ceiling-frameBudget.Input)*fullHistory/max(1, budget.Input-frameBudget.Input))
	var record *messageview.Continuation
	if view != nil && view.Continuation != nil {
		record = messageview.CloneContinuation(view.Continuation)
	}
	for step := 0; step < 12; step++ {
		if step == 11 {
			capacity = 1
		}
		shrinkTools := capacity <= 1 || hasOversizedToolBody(projection.history)
		rows, err := m.fitRequestHistory(ctx, sess, projection.history, omission, record, cfg, capacity, shrinkTools)
		if err != nil {
			return req, build, err
		}
		observability.RecordPhaseWork(ctx, 1)
		candidate := req
		candidate.Messages = projection.replace(rows)
		budget = measure(candidate)
		if budget.Err != nil {
			return req, build, budget.Err
		}
		if budget.Input <= ceiling {
			if req.MaxTokens <= 0 && (budget.Output <= 0 || budget.Input+budget.Output+budget.Headroom > budget.Window) {
				candidate.MaxTokens = budget.Window - budget.Headroom - budget.Input
			}
			note(rows)
			return candidate, build, nil
		}
		if capacity <= 1 {
			available := budget.Window - budget.Headroom - budget.Input
			if req.MaxTokens <= 0 && budget.Input <= inputLimit && available >= max(128, budget.MinimumOutput) {
				candidate.MaxTokens = available
				note(rows)
				return candidate, build, nil
			}
			break
		}
		capacity = max(1, min(capacity-1, capacity*3/4))
	}
	if !preview && policies != nil {
		if fitted, policyBuild, deferred, err := m.fitPolicyFrame(ctx, sess, req, projection.history, omission, record, cfg, budgets, policies, policyGroups, measure, reserve); deferred || err != nil {
			return fitted, policyBuild, err
		}
	}
	return req, build, &failure.ProviderContextTooSmallError{ProviderID: provider, Model: model,
		PromptTokens: budget.Input, CompletionReserve: reserve, MaxContext: min(budget.Window, inputLimit+reserve)}
}

// requestInputLimit caps input at the hard ceiling. A standing frame that alone
// approaches the ceiling, as on a small local model, keeps a quarter of it for
// history rather than refusing every turn; the provider window still applies.
func requestInputLimit(hard, frameInput int) int {
	if hard <= 0 {
		return math.MaxInt / 2
	}
	return max(hard, frameInput+hard/4)
}

// requestView returns the published view only while its source is current;
// omissions are named separately from what it covers.
func (m *Service) requestView(ctx context.Context, sess *api.Session) *store.CompactionView {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.compactionStore == nil) || sess == nil {
		return nil
	}
	view, ok, err := m.compactionStore.GetCompactionView(ctx, sess.ID)
	if err != nil || !ok {
		return nil
	}
	if current, err := m.compactionStore.CompactionViewCurrent(ctx, sess.ID, view.CoveredThroughOrd, view.CoveredThroughID, view.SourceSeq); err != nil || !current {
		return nil
	}
	return view
}

// requestOmission is what later fitting needs to name an interval unchanged:
// the coverage it starts after and any row a held cut already removed.
type requestOmission struct {
	source         historySource
	view           *store.CompactionView
	firstDropped   int64
	throughDropped int64
}

// applyFitCut replays a held fit cutoff, so requests after the one that chose it
// render the same rows and notice without refitting.
func (m *Service) applyFitCut(ctx context.Context, sess *api.Session, key cutoffKey, view *store.CompactionView, rows, canonical []api.Message, cfg compaction.CompactionConfig, preview bool) ([]api.Message, requestOmission, cutoffMark, int64, error) {
	omission := requestOmission{view: view, source: newHistorySource(rows, store.EarlierMessages{}, canonical)}
	if m == nil || sess == nil || len(rows) == 0 {
		return rows, omission, cutoffMark{}, 0, nil
	}
	var heldMark cutoffMark
	var bodies int64
	if preview {
		heldMark, bodies = m.cutoffs.peekHeldFitMark(key, sess.ID, rows)
	} else {
		heldMark, bodies = m.cutoffs.heldFitMark(key, sess.ID, rows)
	}
	if bodies > 0 && historyReadable(ctx) {
		rows = projectToolBodiesThrough(ctx, rows, bodies)
	}
	rows, err := replayReports(ctx, rows, m.cutoffs.heldReports(key, sess.ID, rows))
	if err != nil {
		return nil, omission, heldMark, bodies, err
	}
	if heldMark.ord == 0 {
		return rows, omission, heldMark, bodies, nil
	}
	kept, firstDropped := rowsFromCut(promptassembly.MarkContextPins(sess, rows, min(8192, max(0, cfg.HardCeilingTokens/5))), heldMark.ord)
	_, throughDropped := omittedOrdinals(rows, compaction.ContextMessagesFromAPI(kept))
	omission.firstDropped = firstDropped
	omission.throughDropped = throughDropped
	out, err := withOmissionNotice(ctx, kept, omission, firstDropped, throughDropped, true)
	return out, omission, heldMark, bodies, err
}

// rowsFromCut drops unpinned canonical rows below held and any earlier notice.
func rowsFromCut(rows []api.Message, held int64) ([]api.Message, int64) {
	bounds := indexDraftExchanges(rows)
	kept := rows[:0:0]
	firstDropped := int64(0)
	for _, row := range rows {
		lo := bounds.minOrd(row)
		switch {
		case row.RequestAssembly.Role.Properties().HistoryBoundary || messageview.IsHistoryCoverageNotice(row):
		case row.Ord > 0 && lo < held && !row.ContextPinned:
			if firstDropped == 0 || lo < firstDropped {
				firstDropped = lo
			}
		default:
			kept = append(kept, row)
		}
	}
	return kept, firstDropped
}

// interval returns where the notice goes and the ordinals it names, derived the
// same way whether this request cut the rows or an earlier one did.
func (o requestOmission) interval(kept []api.Message, firstDropped, throughDropped int64) (at int, from, through int64) {
	if o.firstDropped > 0 && (firstDropped == 0 || o.firstDropped < firstDropped) {
		firstDropped = o.firstDropped
	}
	throughDropped = max(throughDropped, o.throughDropped)
	covered := int64(0)
	if o.view != nil {
		covered = o.view.CoveredThroughOrd
	}
	at = slices.IndexFunc(kept, func(row api.Message) bool {
		if row.Ord <= 0 {
			return false
		}
		if throughDropped > 0 {
			return row.Ord > throughDropped && (!row.ContextPinned || row.Ord > covered)
		}
		return !row.ContextPinned && (row.Ord > covered || firstDropped > 0)
	})
	if at < 0 {
		return 0, 1, 0
	}
	through = kept[at].Ord - 1
	for slices.ContainsFunc(kept, func(row api.Message) bool { return row.Ord == through }) {
		through--
	}
	from = covered + 1
	if firstDropped > 0 {
		from = min(from, firstDropped)
	}
	return at, from, through
}

func withOmissionNotice(ctx context.Context, kept []api.Message, omission requestOmission, firstDropped, throughDropped int64, prior bool) ([]api.Message, error) {
	if firstDropped == 0 && omission.firstDropped == 0 && !prior {
		return kept, nil
	}
	_, from, through := omission.interval(kept, firstDropped, throughDropped)
	if from > through {
		return kept, nil
	}
	notices, err := omissionNoticesInSourceRange(ctx, omission.source, from-1, through+1, kept)
	if err != nil || len(notices) == 0 {
		return kept, err
	}
	return insertHistoryCoverageNotices(kept, notices, through+1), nil
}

func (m *Service) fitRequestHistory(ctx context.Context, sess *api.Session, history []api.Message, omission requestOmission, record *messageview.Continuation, cfg compaction.CompactionConfig, tokens int, shrinkTools bool) ([]api.Message, error) {
	rows := make([]api.Message, 0, len(history))
	prior := false
	priorNoticeTokens := 0
	for i, row := range history {
		if row.RequestAssembly.Role == requestframe.HistoryCoverage || messageview.IsHistoryCoverageNotice(row) {
			prior = true
			priorNoticeTokens += compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI([]api.Message{row}))
			for _, after := range history[i+1:] {
				if after.Ord > 0 {
					omission.throughDropped = max(omission.throughDropped, after.Ord-1)
					break
				}
			}
			continue
		}
		rows = append(rows, row)
	}
	if record != nil && record.ThroughOrd > 0 {
		record = messageview.CloneContinuation(record)
		record.Window = cfg.ModelContextWindow
		text, err := compaction.RenderContinuation(ctx, record, max(192, tokens/3))
		if err != nil {
			return nil, err
		}
		kept := rows[:0:0]
		for _, row := range rows {
			if record.Level == messageview.ContinuationLevelReferences && row.CompactionCheckpoint {
				continue
			}
			if messageview.IsCompactionSummary(row.ContentParts) {
				row.Content = text
				row.ContentParts = append([]api.MessageContentPart(nil), row.ContentParts...)
				row.ContentParts[0].Content = text
				row.ContextPinned = true
			}
			kept = append(kept, row)
		}
		rows = kept
	} else {
		// An unvalidated summary establishes nothing; dropped rows get a named omission.
		kept := rows[:0:0]
		for _, row := range rows {
			if !isCompactionSummaryOrCheckpoint(row) {
				kept = append(kept, row)
			}
		}
		rows = kept
	}
	lastOrd := int64(0)
	for _, row := range rows {
		lastOrd = max(lastOrd, row.Ord)
	}
	noticeTokens := 0
	if lastOrd > 0 {
		sized, err := omissionNotice(ctx, historyCoverageNoticeID, lastOrd, lastOrd, omission.source.reports)
		if err != nil {
			return nil, err
		}
		noticeTokens = compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI([]api.Message{*sized}))
	}
	rows = promptassembly.MarkContextPins(sess, rows, min(8192, max(0, tokens/5)))
	reserve := cfg.AdvanceReserve(tokens)
	canShrinkTools := shrinkTools && m != nil && (m.sessionStore != nil && m.transcriptStore != nil && m.compactionStore != nil) && historyReadable(ctx)
	if canShrinkTools {
		// Sized below the whole allocation so the projection and tail hold across appends.
		toolTokens := max(1, tokens-noticeTokens-reserve)
		rows = extendBodyProjection(ctx, rows, projectRecordedToolBodies(ctx, rows, toolTokens))
		if retained := retainedToolTailMessages(rows, toolTokens); retained > 0 {
			cfg.KeepRecentMessages = retained
		}
	}
	contexts := compaction.ContextMessagesFromAPI(rows)
	fitTokens := tokens
	if prior && priorNoticeTokens > 0 {
		fitTokens = max(1, tokens-priorNoticeTokens)
	}
	fitted := compaction.DeterministicFitWithReserve(ctx, cfg, contexts, fitTokens, reserve)
	if canShrinkTools && compaction.EstimateMessagesTokens(fitted) > fitTokens {
		rows = projectOlderToolBodies(ctx, rows)
		cfg.KeepRecentMessages = max(1, retainedToolTailMessages(rows, 0))
		contexts = compaction.ContextMessagesFromAPI(rows)
		fitted = compaction.DeterministicFitWithReserve(ctx, cfg, contexts, fitTokens, reserve)
	}
	rows, fitted, err := fitReports(ctx, cfg, rows, fitted, fitTokens, reserve)
	if err != nil {
		return nil, err
	}
	contexts = compaction.ContextMessagesFromAPI(rows)
	firstDropped, through := omittedOrdinals(rows, fitted)
	if through > 0 {
		var err error
		if fitted, err = fitWithOmissionNotice(ctx, cfg, contexts, rows, omission, fitted, tokens, reserve, firstDropped, through); err != nil {
			return nil, err
		}
		firstDropped, through = omittedOrdinals(rows, fitted)
	}
	return withOmissionNotice(ctx, compaction.ContextMessagesToAPI(fitted, rows), omission, firstDropped, through, prior)
}

func uniqueFitRefPrefix(rows []api.Message) string {
	prefix := "__fit-omission-ref:"
	for slices.ContainsFunc(rows, func(r api.Message) bool { return strings.HasPrefix(r.ID, prefix) }) {
		prefix += "_"
	}
	return prefix
}

func stripTemporaryFitRefs(fitted []compaction.ContextMessage, refPrefix string, rows []api.Message) []compaction.ContextMessage {
	canonicalByID := make(map[string]bool, len(rows))
	for _, r := range rows {
		if r.Ord > 0 && r.ID != "" {
			canonicalByID[r.ID] = true
		}
	}
	kept := fitted[:0:0]
	for _, row := range fitted {
		if strings.HasPrefix(row.ID, refPrefix) {
			continue
		}
		if row.ID == "host-context-trim-notice" && !canonicalByID[row.ID] {
			continue
		}
		kept = append(kept, row)
	}
	return kept
}

// fitWithOmissionNotice refits with every disjoint omission notice pinned via
// unique temporary budget references, stripping only those references before
// computing omittedOrdinals so canonical rows can never collide by ID.
func fitWithOmissionNotice(
	ctx context.Context,
	cfg compaction.CompactionConfig,
	contexts []compaction.ContextMessage,
	rows []api.Message,
	omission requestOmission,
	initial []compaction.ContextMessage,
	tokens, reserve int,
	from, through int64,
) ([]compaction.ContextMessage, error) {
	refPrefix := uniqueFitRefPrefix(rows)
	fitted := initial
	for range 2 {
		keptAPI := compaction.ContextMessagesToAPI(fitted, rows)
		_, ivFrom, ivThrough := omission.interval(keptAPI, from, through)
		var notices []api.Message
		if ivFrom > 0 && ivFrom <= ivThrough {
			var err error
			notices, err = omissionNoticesInSourceRange(ctx, omission.source, ivFrom-1, ivThrough+1, keptAPI)
			if err != nil {
				return nil, err
			}
		}
		if len(notices) == 0 {
			notice, err := omissionFallbackNotice(ctx, historyCoverageNoticeID, 0)
			if err != nil {
				return nil, err
			}
			notices = []api.Message{*notice}
		}
		refs := make([]compaction.ContextMessage, 0, len(notices)+len(contexts))
		for i, notice := range notices {
			refs = append(refs, compaction.ContextMessage{
				ID:   refPrefix + strconv.Itoa(i),
				Role: string(notice.Role),
				ContextMessageProvenance: compaction.ContextMessageProvenance{
					Origin: notice.Origin, Authority: notice.Authority, TrustTier: notice.TrustTier,
				},
				Content: notice.Content, ContextPinned: true,
			})
		}
		refs = append(refs, contexts...)
		fitted = stripTemporaryFitRefs(
			compaction.DeterministicFitWithReserve(ctx, cfg, refs, tokens, reserve),
			refPrefix,
			rows,
		)
		nextFrom, nextThrough := omittedOrdinals(rows, fitted)
		if nextFrom == from && nextThrough == through {
			break
		}
		from, through = nextFrom, nextThrough
	}
	return fitted, nil
}

// omittedOrdinals spans the canonical rows a fit left out; zero means none.
func omittedOrdinals(original []api.Message, fitted []compaction.ContextMessage) (int64, int64) {
	bounds := indexDraftExchanges(original)
	kept := make(map[string]bool, len(fitted))
	for _, row := range fitted {
		kept[row.ID] = true
	}
	var from, through int64
	for _, row := range original {
		if row.Ord <= 0 || kept[row.ID] {
			continue
		}
		lo := bounds.minOrd(row)
		if from == 0 || lo < from {
			from = lo
		}
		through = max(through, bounds.maxOrdFor(row))
	}
	return from, through
}
