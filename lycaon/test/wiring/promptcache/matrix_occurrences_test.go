package promptcache

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
	"github.com/lycaon/lycaon/test/wiring"
)

const parkedVerificationToolName = "verify_parked"

type wireBodyFeatures struct {
	MaxAssistantToolBatch int
	MatchedOrderedResults int
	ParkedEpisodeIDs      []string
	WireViolations        []string
}

type capturedWireRecord struct {
	TransportID  string
	ProducerKind modelcall.SessionProducerKind
	StatusCode   int
	Features     wireBodyFeatures
}

// inspectWireRequestBody parses captured wire JSON from /chat/completions or
// /messages to verify unique nonempty tool-call/result IDs in order, measure
// the widest assistant tool-call batch, and extract logical parked episode IDs.
func inspectWireRequestBody(path string, body []byte) (wireBodyFeatures, error) {
	if path == "/messages" {
		return inspectAnthropicWireBody(body)
	}
	return inspectOpenAIWireBody(body)
}

func evaluateToolBatch(
	callIDs []string,
	callNames []string,
	resultIDs []string,
	seenAllCalls map[string]bool,
	seenAllResults map[string]bool,
	out *wireBodyFeatures,
) {
	batchCalls := make([]string, 0, len(callIDs))
	batchCallIdx := make(map[string]int, len(callIDs))
	for i, id := range callIDs {
		if strings.TrimSpace(id) == "" {
			out.WireViolations = append(out.WireViolations, fmt.Sprintf("empty_tool_call_id@pos=%d", i))
			continue
		}
		if seenAllCalls[id] {
			out.WireViolations = append(out.WireViolations, fmt.Sprintf("duplicate_tool_call_id:%s", id))
			continue
		}
		seenAllCalls[id] = true
		batchCallIdx[id] = len(batchCalls)
		batchCalls = append(batchCalls, id)
	}

	orderedMatches := 0
	matchedSet := make(map[string]bool, len(resultIDs))
	for i, rid := range resultIDs {
		if strings.TrimSpace(rid) == "" {
			out.WireViolations = append(out.WireViolations, fmt.Sprintf("empty_tool_result_id@pos=%d", i))
			continue
		}
		if seenAllResults[rid] {
			out.WireViolations = append(out.WireViolations, fmt.Sprintf("duplicate_tool_result_id:%s", rid))
			continue
		}
		seenAllResults[rid] = true
		wantIdx, ok := batchCallIdx[rid]
		if !ok {
			out.WireViolations = append(out.WireViolations, fmt.Sprintf("unmatched_tool_result_id:%s", rid))
			continue
		}
		if wantIdx != orderedMatches {
			out.WireViolations = append(out.WireViolations, fmt.Sprintf("tool_result_order_mismatch:%s@pos=%d(want=%d)", rid, i, wantIdx))
			continue
		}
		orderedMatches++
		matchedSet[rid] = true
	}

	for i, id := range callIDs {
		if i < len(callNames) && callNames[i] == parkedVerificationToolName && matchedSet[id] {
			out.ParkedEpisodeIDs = append(out.ParkedEpisodeIDs, id)
		}
	}
	if len(batchCalls) > out.MaxAssistantToolBatch ||
		(len(batchCalls) == out.MaxAssistantToolBatch && orderedMatches > out.MatchedOrderedResults) {
		out.MaxAssistantToolBatch = len(batchCalls)
		out.MatchedOrderedResults = orderedMatches
	}
}

func inspectOpenAIWireBody(body []byte) (wireBodyFeatures, error) {
	var payload struct {
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return wireBodyFeatures{}, fmt.Errorf("decode openai wire body: %w", err)
	}
	var out wireBodyFeatures
	seenCalls := make(map[string]bool)
	seenResults := make(map[string]bool)

	for i := 0; i < len(payload.Messages); i++ {
		msg := payload.Messages[i]
		if msg.Role != "assistant" || len(msg.ToolCalls) == 0 {
			continue
		}
		callIDs := make([]string, len(msg.ToolCalls))
		callNames := make([]string, len(msg.ToolCalls))
		for j, tc := range msg.ToolCalls {
			callIDs[j] = tc.ID
			callNames[j] = tc.Function.Name
		}
		var resultIDs []string
		for k := i + 1; k < len(payload.Messages) && payload.Messages[k].Role == "tool"; k++ {
			resultIDs = append(resultIDs, payload.Messages[k].ToolCallID)
		}
		evaluateToolBatch(callIDs, callNames, resultIDs, seenCalls, seenResults, &out)
	}
	return out, nil
}

func inspectAnthropicWireBody(body []byte) (wireBodyFeatures, error) {
	var payload struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return wireBodyFeatures{}, fmt.Errorf("decode anthropic wire body: %w", err)
	}
	type block struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		Name      string `json:"name"`
		ToolUseID string `json:"tool_use_id"`
	}
	parsed := make([][]block, len(payload.Messages))
	for i, msg := range payload.Messages {
		_ = json.Unmarshal(msg.Content, &parsed[i])
	}
	var out wireBodyFeatures
	seenCalls := make(map[string]bool)
	seenResults := make(map[string]bool)

	for i, msg := range payload.Messages {
		if msg.Role != "assistant" {
			continue
		}
		var callIDs, callNames []string
		for _, b := range parsed[i] {
			if b.Type == "tool_use" {
				callIDs = append(callIDs, b.ID)
				callNames = append(callNames, b.Name)
			}
		}
		if len(callIDs) == 0 {
			continue
		}
		var resultIDs []string
		if i+1 < len(payload.Messages) && payload.Messages[i+1].Role == "user" {
			for _, b := range parsed[i+1] {
				if b.Type == "tool_result" {
					resultIDs = append(resultIDs, b.ToolUseID)
				}
			}
		}
		evaluateToolBatch(callIDs, callNames, resultIDs, seenCalls, seenResults, &out)
	}
	return out, nil
}

// expectedAdapterCountsFromSpec derives exact per-producer logical send counts
// strictly from WorkloadScript and WindowCell, independently of observed sends.
func expectedAdapterCountsFromSpec(w WorkloadScript, win WindowCell) map[modelcall.SessionProducerKind]int {
	coordTurns := 2 // cold turn 1 + warm append-only turn 2
	if w.WideBatchToolCount > 0 {
		coordTurns++
	}
	coordTurns += w.ParkedVerificationSteps
	if win.CrossesMaxLiveCeiling {
		coordTurns++
	}
	counts := map[modelcall.SessionProducerKind]int{
		modelcall.ProducerCoordinator:  coordTurns,
		modelcall.ProducerSessionTitle: 1,
	}
	if w.WorkerCount > 0 {
		counts[modelcall.ProducerWorker] = w.WorkerCount
		counts[modelcall.ProducerBriefingWorkerResult] = w.WorkerCount
	}
	if w.FullReductionCount > 0 {
		counts[modelcall.ProducerCompactionInitial] = w.FullReductionCount
		counts[modelcall.ProducerCompactionRetry] = 1
		counts[modelcall.ProducerCompactionChunk] = w.FullReductionCount
	}
	if w.LateEnrichmentCount > 0 {
		counts[modelcall.ProducerCompactionEnrichment] = w.LateEnrichmentCount
	}
	if w.WarmPredictionCount > 0 {
		counts[modelcall.ProducerWarmSeed] = w.WarmPredictionCount
	}
	if w.ConcurrentUtilityVariant {
		counts[modelcall.ProducerCurate] = 1
	}
	return counts
}

// verifyWorkloadDeclaredOccurrences independently verifies exact declared
// occurrence counts, HTTP 200 completions, unique logical parked verification
// episodes, and ordered unique wide-batch tool width against WorkloadScript.
func verifyWorkloadDeclaredOccurrences(
	spec WorkloadScript,
	observed []ObservedWireAttempt,
	records []capturedWireRecord,
) error {
	var errs []string
	if len(observed) != len(records) {
		errs = append(errs, fmt.Sprintf("observed attempt count %d != wire record count %d", len(observed), len(records)))
	}
	completedByProducer := make(map[modelcall.SessionProducerKind]map[string]bool)
	for i, att := range observed {
		if att.StatusCode != http.StatusOK {
			errs = append(errs, fmt.Sprintf("attempt[%d] (%s %q): incomplete HTTP status %d", i, att.ProducerKind, att.TransportID, att.StatusCode))
			continue
		}
		if completedByProducer[att.ProducerKind] == nil {
			completedByProducer[att.ProducerKind] = make(map[string]bool)
		}
		completedByProducer[att.ProducerKind][att.TransportID] = true
	}

	checkCount := func(label string, kind modelcall.SessionProducerKind, want int) {
		got := len(completedByProducer[kind])
		if got != want {
			errs = append(errs, fmt.Sprintf("%s (%s): completed %d != declared %d", label, kind, got, want))
		}
	}
	wantRetry := 0
	if spec.FullReductionCount > 0 {
		wantRetry = 1
	}
	wantCurate := 0
	if spec.ConcurrentUtilityVariant {
		wantCurate = 1
	}
	checkCount("full reduction initial", modelcall.ProducerCompactionInitial, spec.FullReductionCount)
	checkCount("full reduction retry", modelcall.ProducerCompactionRetry, wantRetry)
	checkCount("full reduction chunk", modelcall.ProducerCompactionChunk, spec.FullReductionCount)
	checkCount("late enrichment", modelcall.ProducerCompactionEnrichment, spec.LateEnrichmentCount)
	checkCount("warm prediction", modelcall.ProducerWarmSeed, spec.WarmPredictionCount)
	checkCount("worker turns", modelcall.ProducerWorker, spec.WorkerCount)
	checkCount("worker result briefing", modelcall.ProducerBriefingWorkerResult, spec.WorkerCount)
	checkCount("concurrent curate", modelcall.ProducerCurate, wantCurate)
	checkCount("session title", modelcall.ProducerSessionTitle, 1)

	maxBatch := 0
	maxBatchMatched := 0
	parkedEpisodeObs := make(map[string]int)
	for i, rec := range records {
		if rec.StatusCode != http.StatusOK {
			errs = append(errs, fmt.Sprintf("wire record[%d] (%s %q): incomplete HTTP status %d", i, rec.ProducerKind, rec.TransportID, rec.StatusCode))
			continue
		}
		for _, v := range rec.Features.WireViolations {
			errs = append(errs, fmt.Sprintf("wire record[%d] (%s %q): %s", i, rec.ProducerKind, rec.TransportID, v))
		}
		if rec.ProducerKind != modelcall.ProducerCoordinator {
			continue
		}
		if rec.Features.MaxAssistantToolBatch > maxBatch ||
			(rec.Features.MaxAssistantToolBatch == maxBatch && rec.Features.MatchedOrderedResults > maxBatchMatched) {
			maxBatch = rec.Features.MaxAssistantToolBatch
			maxBatchMatched = rec.Features.MatchedOrderedResults
		}
		for _, epID := range rec.Features.ParkedEpisodeIDs {
			parkedEpisodeObs[epID]++
		}
	}

	if spec.WideBatchToolCount > 0 {
		if maxBatch != spec.WideBatchToolCount || maxBatchMatched != spec.WideBatchToolCount {
			errs = append(errs, fmt.Sprintf(
				"wide-batch tool width mismatch: observed max %d tool_calls (%d ordered tool results) != declared WideBatchToolCount %d",
				maxBatch, maxBatchMatched, spec.WideBatchToolCount,
			))
		}
	}
	for epID, count := range parkedEpisodeObs {
		if count > 1 {
			errs = append(errs, fmt.Sprintf("duplicate parked verification episode %q observed %d times", epID, count))
		}
	}
	if len(parkedEpisodeObs) != spec.ParkedVerificationSteps {
		errs = append(errs, fmt.Sprintf(
			"parked verification episodes: completed %d != declared ParkedVerificationSteps %d",
			len(parkedEpisodeObs), spec.ParkedVerificationSteps,
		))
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

func buildWideBatchMessages(
	standingText, nestedText, historyTurn1, historyTurn2 string,
	toolCount int,
) []api.Message {
	toolCalls := make([]api.ToolCall, 0, toolCount)
	toolResults := make([]api.Message, 0, toolCount)
	for i := 1; i <= toolCount; i++ {
		callID := fmt.Sprintf("call_wb_%02d", i)
		path := fmt.Sprintf("pkg/mod%03d.go", i)
		toolCalls = append(toolCalls, api.ToolCall{
			ID:   callID,
			Name: "read",
			Args: map[string]any{"path": path},
		})
		toolResults = append(toolResults, api.Message{
			Role:    api.MessageRoleTool,
			Content: fmt.Sprintf("package modpkg\n// file %s\nfunc Anchor%03d() string { return %q }\n", path, i, path),
			ToolResult: &api.ToolResult{
				ToolCallID: callID,
				Tool:       "read",
			},
		})
	}
	msgs := []api.Message{
		{Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
		{Role: api.MessageRoleUser, Content: nestedText + "\n" + historyTurn1},
		{Role: api.MessageRoleAssistant, Content: "ok"},
		{Role: api.MessageRoleUser, Content: historyTurn2},
		{Role: api.MessageRoleAssistant, ToolCalls: toolCalls},
	}
	msgs = append(msgs, toolResults...)
	msgs = append(msgs, api.Message{
		Role:                  api.MessageRoleUser,
		Content:               fmt.Sprintf("Synthesize all %d wide-batch module reads.", toolCount),
		PromptCacheBreakpoint: api.PromptCacheTierHistory,
	})
	return msgs
}

func buildParkedVerificationMessages(
	standingText, nestedText, historyTurn1 string,
	episode int,
) []api.Message {
	callID := fmt.Sprintf("call_parked_verify_%02d", episode)
	return []api.Message{
		{Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
		{Role: api.MessageRoleUser, Content: nestedText + "\n" + historyTurn1},
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{
				ID:   callID,
				Name: parkedVerificationToolName,
				Args: map[string]any{"episode": episode, "target": "test:digest"},
			}},
		},
		{
			Role:    api.MessageRoleTool,
			Content: fmt.Sprintf("parked verification episode %d settled: status=0", episode),
			ToolResult: &api.ToolResult{
				ToolCallID: callID,
				Tool:       parkedVerificationToolName,
			},
		},
		{
			Role:                  api.MessageRoleUser,
			Content:               fmt.Sprintf("Resume after parked verification episode %d.", episode),
			PromptCacheBreakpoint: api.PromptCacheTierHistory,
		},
	}
}

func dispatchWorkloadDeclaredEpisodes(
	t *testing.T,
	reg *llm.Registry,
	loopURL string,
	route matrixRouteSpec,
	claudePolicy, oaiPolicy providerprofile.PromptCachePolicy,
	w WorkloadScript,
	sessID, cellName, standingText, nestedText, historyTurn1, historyTurn2 string,
) {
	t.Helper()
	dispatchUtility := func(kind modelcall.SessionProducerKind, purpose, suffix, body string, step int) {
		uReq := modelcall.CompletionRequest{
			Model: route.modelID,
			Debug: modelcall.RequestDebug{
				SessionID:    sessID,
				AgentType:    "utility",
				Purpose:      purpose,
				ProducerKind: kind,
			},
			Messages: []api.Message{
				{Role: api.MessageRoleSystem, Content: "Utility producer: " + string(kind)},
				{Role: api.MessageRoleUser, Content: body},
			},
			ControlCapture: &modelcall.RequestControlCapture{},
		}
		_, dErr := dispatchScreenedAdapterCall(t, reg, loopURL, route, claudePolicy, oaiPolicy, cellName+":"+suffix, step, uReq)
		testutil.FailErr(t, "dispatch "+string(kind), dErr)
	}

	if w.WideBatchToolCount > 0 {
		wbReq := modelcall.CompletionRequest{
			Model: route.modelID,
			Debug: modelcall.RequestDebug{
				SessionID:    sessID,
				AgentType:    "coordinator",
				Purpose:      "turn",
				ProducerKind: modelcall.ProducerCoordinator,
			},
			Messages:       buildWideBatchMessages(standingText, nestedText, historyTurn1, historyTurn2, w.WideBatchToolCount),
			ControlCapture: &modelcall.RequestControlCapture{},
		}
		_, wbErr := dispatchScreenedAdapterCall(t, reg, loopURL, route, claudePolicy, oaiPolicy, cellName+":coord:wide_batch", 4, wbReq)
		testutil.FailErr(t, "wide-batch coordinator turn", wbErr)
	}

	for ep := 1; ep <= w.ParkedVerificationSteps; ep++ {
		pvReq := modelcall.CompletionRequest{
			Model: route.modelID,
			Debug: modelcall.RequestDebug{
				SessionID:    sessID,
				AgentType:    "coordinator",
				Purpose:      "turn",
				ProducerKind: modelcall.ProducerCoordinator,
			},
			Messages:       buildParkedVerificationMessages(standingText, nestedText, historyTurn1, ep),
			ControlCapture: &modelcall.RequestControlCapture{},
		}
		_, pvErr := dispatchScreenedAdapterCall(t, reg, loopURL, route, claudePolicy, oaiPolicy, fmt.Sprintf("%s:coord:parked_verify:%d", cellName, ep), 50+ep, pvReq)
		testutil.FailErr(t, fmt.Sprintf("parked verification episode %d", ep), pvErr)
	}

	if w.WorkerCount > 0 {
		var wg sync.WaitGroup
		workerErrs := make([]error, w.WorkerCount)
		for idx := 0; idx < w.WorkerCount; idx++ {
			wg.Add(1)
			go func(workerIdx int) {
				defer wg.Done()
				wReq := modelcall.CompletionRequest{
					Model: route.modelID,
					Debug: modelcall.RequestDebug{
						SessionID:    fmt.Sprintf("%s-w%d", sessID, workerIdx),
						AgentType:    "worker",
						Purpose:      "turn",
						ProducerKind: modelcall.ProducerWorker,
					},
					Messages: []api.Message{
						{Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
						{Role: api.MessageRoleUser, Content: fmt.Sprintf("worker %d scoped task payload", workerIdx), PromptCacheBreakpoint: api.PromptCacheTierHistory},
					},
					ControlCapture: &modelcall.RequestControlCapture{},
				}
				_, workerErrs[workerIdx] = dispatchScreenedAdapterCall(
					t, reg, loopURL, route, claudePolicy, oaiPolicy,
					fmt.Sprintf("%s:worker:%d", cellName, workerIdx), 10+workerIdx, wReq,
				)
			}(idx)
		}
		wg.Wait()
		for idx, wErr := range workerErrs {
			testutil.FailErr(t, fmt.Sprintf("worker %d", idx), wErr)
		}
		for idx := 1; idx <= w.WorkerCount; idx++ {
			dispatchUtility(modelcall.ProducerBriefingWorkerResult, "worker_result", fmt.Sprintf("worker_brief:%d", idx), fmt.Sprintf("worker %d delivery summary", idx), 20+idx)
		}
	}

	if w.FullReductionCount > 0 {
		for ep := 1; ep <= w.FullReductionCount; ep++ {
			dispatchUtility(modelcall.ProducerCompactionInitial, "compaction", fmt.Sprintf("comp_init:%d", ep), fmt.Sprintf("initial compaction slice %d", ep), 30+ep)
			dispatchUtility(modelcall.ProducerCompactionChunk, "compaction", fmt.Sprintf("comp_chunk:%d", ep), fmt.Sprintf("chunk compaction slice %d", ep), 40+ep)
		}
		dispatchUtility(modelcall.ProducerCompactionRetry, "compaction", "comp_retry:1", "retry compaction slice 1", 39)
	}
	for ep := 1; ep <= w.LateEnrichmentCount; ep++ {
		dispatchUtility(modelcall.ProducerCompactionEnrichment, "compaction", fmt.Sprintf("comp_enrich:%d", ep), fmt.Sprintf("late enrichment slice %d", ep), 60+ep)
	}
	for ep := 1; ep <= w.WarmPredictionCount; ep++ {
		dispatchUtility(modelcall.ProducerWarmSeed, "warm_seed", fmt.Sprintf("warm_seed:%d", ep), fmt.Sprintf("warm prediction seed %d", ep), 70+ep)
	}
	dispatchUtility(modelcall.ProducerSessionTitle, "session_title", "title:1", "name this session", 80)
	if w.ConcurrentUtilityVariant {
		dispatchUtility(modelcall.ProducerCurate, "curate", "curate:1", "curate session snapshot", 81)
	}
}

func dropLastOccurrence(
	attempts []ObservedWireAttempt,
	records []capturedWireRecord,
	match func(ObservedWireAttempt, capturedWireRecord) bool,
) ([]ObservedWireAttempt, []capturedWireRecord, bool) {
	idx := -1
	for i := len(attempts) - 1; i >= 0; i-- {
		if match(attempts[i], records[i]) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, nil, false
	}
	outAtt := append([]ObservedWireAttempt(nil), attempts[:idx]...)
	outAtt = append(outAtt, attempts[idx+1:]...)
	outRec := append([]capturedWireRecord(nil), records[:idx]...)
	outRec = append(outRec, records[idx+1:]...)
	return outAtt, outRec, true
}

type occurrenceBaseline struct {
	manifest     AllowanceManifest
	reg          *llm.Registry
	route        matrixRouteSpec
	claudePolicy providerprofile.PromptCachePolicy
	oaiPolicy    providerprofile.PromptCachePolicy
	claudeProf   promptcachesim.ResolvedProfile
	oaiProf      promptcachesim.ResolvedProfile
	standingText string
	nestedText   string
	historyTurn1 string
	historyTurn2 string
	observed     []ObservedWireAttempt
	records      []capturedWireRecord
}

func captureImplementationLongBaseline(t *testing.T) occurrenceBaseline {
	t.Helper()
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)

	var implManifest AllowanceManifest
	found := false
	for _, m := range manifests {
		if m.WorkloadID == "implementation_long" && m.WindowCellID == "131k_auto" {
			implManifest = m
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected implementation_long/131k_auto manifest")
	}
	w := implManifest.Script
	if w.WideBatchToolCount != 8 || w.FullReductionCount != 2 || w.LateEnrichmentCount != 2 || w.WarmPredictionCount != 2 || w.ParkedVerificationSteps != 1 {
		t.Fatalf("unexpected implementation_long declared counts: %+v", w)
	}

	h := wiring.BuildForTest(t)
	reg := h.Sessions.Manager.Coordinator.Model.LLMService.Registry
	if reg == nil {
		t.Fatal("expected non-nil host llm.Registry")
	}
	claudePolicy := providerprofile.PromptCachePolicy{
		Profile: "anthropic",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
	claudeProf := promptcachesim.ResolveProfile(claudePolicy, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(openAIResidency()))
	route := matrixRouteSpec{name: "automatic_prefix", routeID: "fixture-neg-oai-route", routePath: "/chat/completions", modelID: "gpt-5.4", isClaude: false}

	clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC))
	sim := promptcachesim.NewSimulator(clk)
	counter := promptcachesim.NewFixtureCounter("fixture-neg-occ", func(s string) int { return max(1, len(s)/4) })
	loop := newMatrixLoopbackCapture(t, sim, clk, counter, claudeProf, oaiProf, route.routeID, route.modelID)

	standingText := strings.Repeat("standing policy rule block ", 420)
	nestedText := "nested guidance: " + strings.Join(w.NestedGuidanceDirs, ", ")
	historyTurn1 := strings.Repeat("turn one tool evidence payload ", 160)
	historyTurn2 := strings.Repeat("turn two appended evidence payload ", 60)

	for step, userBody := range []string{nestedText + "\n" + historyTurn1, historyTurn2} {
		req := modelcall.CompletionRequest{
			Model: route.modelID,
			Debug: modelcall.RequestDebug{
				SessionID:    "fixture-neg-impl",
				AgentType:    "coordinator",
				Purpose:      "turn",
				ProducerKind: modelcall.ProducerCoordinator,
			},
			Messages: []api.Message{
				{Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
				{Role: api.MessageRoleUser, Content: userBody, PromptCacheBreakpoint: api.PromptCacheTierHistory},
			},
			ControlCapture: &modelcall.RequestControlCapture{},
		}
		_, dErr := dispatchScreenedAdapterCall(t, reg, loop.server.URL, route, claudePolicy, oaiPolicy, fmt.Sprintf("neg:coord:%d", step+1), step+1, req)
		testutil.FailErr(t, fmt.Sprintf("baseline coord %d", step+1), dErr)
	}
	dispatchWorkloadDeclaredEpisodes(
		t, reg, loop.server.URL, route, claudePolicy, oaiPolicy,
		w, "fixture-neg-impl", "neg", standingText, nestedText, historyTurn1, historyTurn2,
	)

	loop.mu.Lock()
	baseObserved := append([]ObservedWireAttempt(nil), loop.attempts...)
	baseRecords := append([]capturedWireRecord(nil), loop.wireRecords...)
	loop.mu.Unlock()

	return occurrenceBaseline{
		manifest:     implManifest,
		reg:          reg,
		route:        route,
		claudePolicy: claudePolicy,
		oaiPolicy:    oaiPolicy,
		claudeProf:   claudeProf,
		oaiProf:      oaiProf,
		standingText: standingText,
		nestedText:   nestedText,
		historyTurn1: historyTurn1,
		historyTurn2: historyTurn2,
		observed:     baseObserved,
		records:      baseRecords,
	}
}

func assertUndersizedWideBatchFails(t *testing.T, base occurrenceBaseline, w WorkloadScript) {
	t.Helper()
	clk7 := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 14, 5, 0, 0, time.UTC))
	sim7 := promptcachesim.NewSimulator(clk7)
	counter7 := promptcachesim.NewFixtureCounter("fixture-neg-wb7", func(s string) int { return max(1, len(s)/4) })
	loop7 := newMatrixLoopbackCapture(t, sim7, clk7, counter7, base.claudeProf, base.oaiProf, base.route.routeID, base.route.modelID)

	req7 := modelcall.CompletionRequest{
		Model: base.route.modelID,
		Debug: modelcall.RequestDebug{
			SessionID:    "fixture-neg-wb7",
			AgentType:    "coordinator",
			Purpose:      "turn",
			ProducerKind: modelcall.ProducerCoordinator,
		},
		Messages:       buildWideBatchMessages(base.standingText, base.nestedText, base.historyTurn1, base.historyTurn2, 7),
		ControlCapture: &modelcall.RequestControlCapture{},
	}
	_, err7 := dispatchScreenedAdapterCall(t, base.reg, loop7.server.URL, base.route, base.claudePolicy, base.oaiPolicy, "neg:coord:wide_batch_7", 4, req7)
	testutil.FailErr(t, "dispatch 7-tool wide batch", err7)

	loop7.mu.Lock()
	rec7 := loop7.wireRecords[0]
	loop7.mu.Unlock()
	mutRecs := append([]capturedWireRecord(nil), base.records...)
	for i := range mutRecs {
		if mutRecs[i].Features.MaxAssistantToolBatch == w.WideBatchToolCount {
			mutRecs[i].Features = rec7.Features
			break
		}
	}
	occErr := verifyWorkloadDeclaredOccurrences(w, base.observed, mutRecs)
	if occErr == nil || !strings.Contains(occErr.Error(), "observed max 7 tool_calls (7 ordered tool results) != declared WideBatchToolCount 8") {
		t.Fatalf("expected undersized wide-batch failure, got: %v", occErr)
	}
}

func assertWireToolIDNegativeControls(t *testing.T) {
	t.Helper()
	dupCallBody := []byte(`{"messages":[
		{"role":"assistant","tool_calls":[
			{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}},
			{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}
		]},
		{"role":"tool","tool_call_id":"c1","content":"ok"}
	]}`)
	f1, err := inspectWireRequestBody("/chat/completions", dupCallBody)
	testutil.FailErr(t, "inspect dup call", err)
	if !strings.Contains(strings.Join(f1.WireViolations, ","), "duplicate_tool_call_id:c1") {
		t.Fatalf("expected duplicate_tool_call_id violation, got %+v", f1)
	}

	dupResultBody := []byte(`{"messages":[
		{"role":"assistant","tool_calls":[
			{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}},
			{"id":"c2","type":"function","function":{"name":"read","arguments":"{}"}}
		]},
		{"role":"tool","tool_call_id":"c1","content":"ok"},
		{"role":"tool","tool_call_id":"c1","content":"ok"}
	]}`)
	f2, err := inspectWireRequestBody("/chat/completions", dupResultBody)
	testutil.FailErr(t, "inspect dup result", err)
	if !strings.Contains(strings.Join(f2.WireViolations, ","), "duplicate_tool_result_id:c1") || f2.MatchedOrderedResults != 1 {
		t.Fatalf("expected duplicate_tool_result_id violation with matched=1, got %+v", f2)
	}

	reorderedBody := []byte(`{"messages":[
		{"role":"assistant","tool_calls":[
			{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}},
			{"id":"c2","type":"function","function":{"name":"read","arguments":"{}"}}
		]},
		{"role":"tool","tool_call_id":"c2","content":"ok"},
		{"role":"tool","tool_call_id":"c1","content":"ok"}
	]}`)
	f3, err := inspectWireRequestBody("/chat/completions", reorderedBody)
	testutil.FailErr(t, "inspect reordered", err)
	if !strings.Contains(strings.Join(f3.WireViolations, ","), "tool_result_order_mismatch:c2") {
		t.Fatalf("expected tool_result_order_mismatch violation, got %+v", f3)
	}
}

// TestDeclaredOccurrenceAndWideBatchNegativeControls verifies that dropping
// a second declared episode, omitting or repeating a parked episode, sending an
// undersized wide-batch turn, or duplicating/reordering tool IDs all fail.
func TestDeclaredOccurrenceAndWideBatchNegativeControls(t *testing.T) {
	base := captureImplementationLongBaseline(t)
	w := base.manifest.Script

	exactManifest := buildAdapterExactManifest(base.manifest, expectedAdapterCountsFromSpec(w, base.manifest.Window))
	reconcileOpts := ReconcileOptions{
		AllowedRoutes:      []string{base.route.routePath},
		AllowedRouteIDs:    []string{base.route.routeID},
		AllowedModels:      []string{base.route.modelID},
		EnforceExactCounts: true,
	}
	if rep := ReconcileObservedAttempts(exactManifest, base.observed, reconcileOpts); len(rep.Violations) > 0 {
		t.Fatalf("baseline reconciliation unexpectedly failed: %v", rep.Violations)
	}
	testutil.FailErr(t, "baseline occurrence verification", verifyWorkloadDeclaredOccurrences(w, base.observed, base.records))

	dropCases := []struct {
		name      string
		match     func(ObservedWireAttempt, capturedWireRecord) bool
		wantRec   string
		wantOccur string
	}{
		{
			name: "dropping second full reduction initial fails",
			match: func(a ObservedWireAttempt, _ capturedWireRecord) bool {
				return a.ProducerKind == modelcall.ProducerCompactionInitial
			},
			wantRec:   "compaction_initial: missing logical sends (1 < expected 2)",
			wantOccur: "full reduction initial (compaction_initial): completed 1 != declared 2",
		},
		{
			name: "dropping second full reduction chunk fails",
			match: func(a ObservedWireAttempt, _ capturedWireRecord) bool {
				return a.ProducerKind == modelcall.ProducerCompactionChunk
			},
			wantRec:   "compaction_chunk: missing logical sends (1 < expected 2)",
			wantOccur: "full reduction chunk (compaction_chunk): completed 1 != declared 2",
		},
		{
			name: "dropping second late enrichment fails",
			match: func(a ObservedWireAttempt, _ capturedWireRecord) bool {
				return a.ProducerKind == modelcall.ProducerCompactionEnrichment
			},
			wantRec:   "compaction_enrichment: missing logical sends (1 < expected 2)",
			wantOccur: "late enrichment (compaction_enrichment): completed 1 != declared 2",
		},
		{
			name: "dropping second warm prediction fails",
			match: func(a ObservedWireAttempt, _ capturedWireRecord) bool {
				return a.ProducerKind == modelcall.ProducerWarmSeed
			},
			wantRec:   "warm_seed: missing logical sends (1 < expected 2)",
			wantOccur: "warm prediction (warm_seed): completed 1 != declared 2",
		},
		{
			name:      "omitting parked verification episode fails",
			match:     func(_ ObservedWireAttempt, r capturedWireRecord) bool { return len(r.Features.ParkedEpisodeIDs) > 0 },
			wantRec:   "coordinator: missing logical sends",
			wantOccur: "parked verification episodes: completed 0 != declared ParkedVerificationSteps 1",
		},
	}

	for _, tc := range dropCases {
		t.Run(tc.name, func(t *testing.T) {
			mutAtt, mutRec, ok := dropLastOccurrence(base.observed, base.records, tc.match)
			if !ok {
				t.Fatalf("baseline missing target episode for %s", tc.name)
			}
			rep := ReconcileObservedAttempts(exactManifest, mutAtt, reconcileOpts)
			if joined := strings.Join(rep.Violations, "\n"); !strings.Contains(joined, tc.wantRec) {
				t.Fatalf("expected reconciliation violation containing %q, got:\n%s", tc.wantRec, joined)
			}
			occErr := verifyWorkloadDeclaredOccurrences(w, mutAtt, mutRec)
			if occErr == nil || !strings.Contains(occErr.Error(), tc.wantOccur) {
				t.Fatalf("expected occurrence error containing %q, got: %v", tc.wantOccur, occErr)
			}
		})
	}

	t.Run("undersized 7-tool wide batch fails real wire verification", func(t *testing.T) {
		assertUndersizedWideBatchFails(t, base, w)
	})
	t.Run("duplicate call IDs, duplicate result IDs, and reordered results fail wire verifier", func(t *testing.T) {
		assertWireToolIDNegativeControls(t)
	})
	t.Run("repeated observation of one parked episode under distinct TransportIDs fails", func(t *testing.T) {
		mutAtt := append([]ObservedWireAttempt(nil), base.observed...)
		mutRec := append([]capturedWireRecord(nil), base.records...)
		var parkedAtt ObservedWireAttempt
		var parkedRec capturedWireRecord
		for i := range base.records {
			if len(base.records[i].Features.ParkedEpisodeIDs) > 0 {
				parkedAtt = base.observed[i]
				parkedRec = base.records[i]
				break
			}
		}
		parkedAtt.TransportID += ":reobserved"
		parkedRec.TransportID += ":reobserved"
		mutAtt = append(mutAtt, parkedAtt)
		mutRec = append(mutRec, parkedRec)
		occErr := verifyWorkloadDeclaredOccurrences(w, mutAtt, mutRec)
		if occErr == nil || !strings.Contains(occErr.Error(), "duplicate parked verification episode") {
			t.Fatalf("expected duplicate parked episode failure, got: %v", occErr)
		}
	})
	t.Run("incomplete non-200 declared episode fails completion reconciliation", func(t *testing.T) {
		mutAtt := append([]ObservedWireAttempt(nil), base.observed...)
		mutRec := append([]capturedWireRecord(nil), base.records...)
		mutAtt[len(mutAtt)-1].StatusCode = http.StatusTooManyRequests
		mutRec[len(mutRec)-1].StatusCode = http.StatusTooManyRequests
		occErr := verifyWorkloadDeclaredOccurrences(w, mutAtt, mutRec)
		if occErr == nil || !strings.Contains(occErr.Error(), "incomplete HTTP status 429") {
			t.Fatalf("expected incomplete status failure, got: %v", occErr)
		}
	})
}
