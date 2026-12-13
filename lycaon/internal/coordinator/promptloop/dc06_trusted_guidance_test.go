package promptloop_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/completioncue"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/reporting"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubTxReconciler struct{}

func (stubTxReconciler) Reconciliation(string) *progress.Reconciliation         { return nil }
func (stubTxReconciler) UnaccountedResults(string) []progress.UnaccountedResult { return nil }
func (stubTxReconciler) AcknowledgeTx(_ context.Context, _ *sql.Tx, _, _ string, handles []string) (progress.AckOutcome, error) {
	return progress.AckOutcome{AccountedJobIDs: handles}, nil
}
func (stubTxReconciler) Release(string, []string) {}

func TestCompletionCuePlacedInDynamicSectionBeforeBoard(t *testing.T) {
	ctx := t.Context()
	steps := []scriptedStep{
		{toolCalls: []api.ToolCall{{ID: "tc-seed", Name: "update_progress", Args: progressSeedArgs("Card 1", "Card 2", "Card 3")}}},
		{toolCalls: []api.ToolCall{{ID: "tc-close1", Name: "update_progress", Args: map[string]any{
			"update": []any{map[string]any{"id": "p1", "state": "done"}},
		}}}},
		{content: "Done."},
	}
	h := newCompletionCueHarness(t, true, steps)
	// Inject realistic standing, history breakpoint, turn-state, and board rows.
	h.loop.Context.Deps.BuildMessages = func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
		out := []api.Message{
			{
				ID:                    "sys-standing",
				Role:                  api.MessageRoleSystem,
				Content:               "standing system preamble",
				Origin:                api.MessageOriginHost,
				Authority:             api.ContentAuthoritySystem,
				TrustTier:             api.ContentTrustTierTrusted,
				PromptCacheBreakpoint: api.PromptCacheTierStanding,
			},
		}
		out = append(out, history...)
		out[len(out)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
		out = append(out,
			api.Message{
				ID:        hostmarker.TurnStateBlockID,
				Role:      api.MessageRoleSystem,
				Content:   "Current progress snapshot:\n- p1: done\n- p2: pending\n- p3: pending",
				Origin:    api.MessageOriginHost,
				Authority: api.ContentAuthorityNone,
				TrustTier: api.ContentTrustTierTrusted,
			},
			api.Message{
				ID:        hostmarker.BoardBlockID,
				Role:      api.MessageRoleSystem,
				Content:   "## Pack board (host)\nActive workers: 0",
				Origin:    api.MessageOriginHost,
				Authority: api.ContentAuthorityNone,
				TrustTier: api.ContentTrustTierTrusted,
			},
		)
		return out, nil
	}

	_, err := h.loop.Run(ctx, promptloop.PromptRunInput{
		SessionID: h.sess.ID,
		Session:   h.sess,
		History:   intentHistory("u-order-1", "Complete cards"),
		ProfileID: "coordinator",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID}},
	})
	testutil.FailErr(t, "loop.Run", err)

	if len(h.llm.requests) < 3 {
		t.Fatalf("expected at least 3 requests, got %d", len(h.llm.requests))
	}
	req := h.llm.requests[2]
	historyIdx, turnStateIdx, cueIdx, boardIdx := -1, -1, -1, -1
	for i, msg := range req.Messages {
		if msg.PromptCacheBreakpoint == api.PromptCacheTierHistory {
			historyIdx = i
		}
		switch msg.ID {
		case hostmarker.TurnStateBlockID:
			turnStateIdx = i
		case "host-plan-completion-cue":
			cueIdx = i
		case hostmarker.BoardBlockID:
			boardIdx = i
		}
	}
	if cueIdx < 0 {
		t.Fatal("expected completion cue on request 2 after p1 closed with 2 pending")
	}
	if historyIdx < 0 || turnStateIdx < 0 || boardIdx < 0 {
		t.Fatalf("missing anchor indices: history=%d turnState=%d board=%d", historyIdx, turnStateIdx, boardIdx)
	}
	if !(historyIdx < turnStateIdx && turnStateIdx < cueIdx && cueIdx < boardIdx) {
		t.Fatalf("invalid dynamic placement: want history(%d) < turnState(%d) < cue(%d) < board(%d)",
			historyIdx, turnStateIdx, cueIdx, boardIdx)
	}
	cue := req.Messages[cueIdx]
	if cue.Origin != api.MessageOriginHost || cue.Authority != api.ContentAuthoritySystem ||
		cue.TrustTier != api.ContentTrustTierTrusted || cue.HostSignalID != completioncue.CodeOutcomeCoverage {
		t.Fatalf("unexpected cue provenance: %+v", cue)
	}
	// Verify provider wire serialization keeps standing and history cache boundaries intact.
	var bps []providerwire.PromptCacheBreakpoint
	for i, msg := range req.Messages {
		if msg.PromptCacheBreakpoint != api.PromptCacheTierNone {
			bps = append(bps, providerwire.PromptCacheBreakpoint{Index: i, Tier: msg.PromptCacheBreakpoint})
		}
	}
	if len(bps) != 2 || bps[0].Tier != api.PromptCacheTierStanding || bps[1].Tier != api.PromptCacheTierHistory {
		t.Fatalf("unexpected cache-prefix boundaries: %+v", bps)
	}
	sysBlocks, wireMsgs := anthropic.ProjectMessages(req.Messages, bps, false, h.sess.ID, "anthropic", "claude-sonnet-4-5")
	wireTools := anthropic.ProjectTools(req.Tools)
	wirePayload, err := json.Marshal(map[string]any{
		"system":   sysBlocks,
		"messages": wireMsgs,
		"tools":    wireTools,
	})
	testutil.FailErr(t, "marshal anthropic wire request", err)
	if len(wirePayload) == 0 || len(wireTools) == 0 {
		t.Fatalf("expected non-empty serialized wire payload and tools")
	}
	tokens := compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(req.Messages))
	if tokens <= 0 {
		t.Fatalf("expected positive token estimate, got %d", tokens)
	}
}

func TestCompletionCueP1TransitionWithSixAcknowledgementsVsSixAcknowledgementsAlone(t *testing.T) {
	ctx := t.Context()

	t.Run("p1 transition plus six acknowledgements yields one eligible event", func(t *testing.T) {
		steps := []scriptedStep{
			{toolCalls: []api.ToolCall{{ID: "tc-seed", Name: "update_progress", Args: progressSeedArgs("P1", "P2", "P3")}}},
			{toolCalls: []api.ToolCall{{ID: "tc-ack-p1", Name: "update_progress", Args: map[string]any{
				"update":              []any{map[string]any{"id": "p1", "state": "done"}},
				"acknowledge_results": []any{"r1", "r2", "r3", "r4", "r5", "r6"},
			}}}},
			{content: "Continuing."},
		}
		h := newCompletionCueHarness(t, true, steps)
		_ = h.reg.Register("update_progress", reporting.ProgressHandler(
			h.progress,
			func(_ context.Context, id string) string { return id },
			stubTxReconciler{},
		))
		_, err := h.loop.Run(ctx, promptloop.PromptRunInput{
			SessionID: h.sess.ID,
			Session:   h.sess,
			History:   intentHistory("u-ack-1", "Review 6 workers"),
			ProfileID: "coordinator",
			ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID}},
		})
		testutil.FailErr(t, "loop.Run", err)
		got := cueCodesInRequests(h.llm.requests)
		if len(got) != 3 || got[0] != "" || got[1] != "" || got[2] != completioncue.CodeOutcomeCoverage {
			t.Fatalf("cue sequence = %v, want ['', '', %q]", got, completioncue.CodeOutcomeCoverage)
		}
	})

	t.Run("six acknowledgements alone yield zero events", func(t *testing.T) {
		steps := []scriptedStep{
			{toolCalls: []api.ToolCall{{ID: "tc-seed", Name: "update_progress", Args: progressSeedArgs("P1", "P2", "P3")}}},
			{toolCalls: []api.ToolCall{{ID: "tc-ack-only", Name: "update_progress", Args: map[string]any{
				"acknowledge_results": []any{"r1", "r2", "r3", "r4", "r5", "r6"},
			}}}},
			{content: "Continuing."},
		}
		h := newCompletionCueHarness(t, true, steps)
		_ = h.reg.Register("update_progress", reporting.ProgressHandler(
			h.progress,
			func(_ context.Context, id string) string { return id },
			stubTxReconciler{},
		))
		_, err := h.loop.Run(ctx, promptloop.PromptRunInput{
			SessionID: h.sess.ID,
			Session:   h.sess,
			History:   intentHistory("u-ack-2", "Review 6 workers"),
			ProfileID: "coordinator",
			ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID}},
		})
		testutil.FailErr(t, "loop.Run", err)
		for i, code := range cueCodesInRequests(h.llm.requests) {
			if code != "" {
				t.Fatalf("request %d emitted cue %q on plain acknowledgements", i, code)
			}
		}
	})
}

func TestCompletionCueSuppressedByStructuredRemedyWithoutMarkingDelivered(t *testing.T) {
	ctx := t.Context()

	t.Run("policy feedback suppresses cue and expires event without marking delivered", func(t *testing.T) {
		policyFeedbackOnce := true
		steps := []scriptedStep{
			{toolCalls: []api.ToolCall{{ID: "tc-seed", Name: "update_progress", Args: progressSeedArgs("P1", "P2", "P3", "P4")}}},
			// Close p1 -> triggers eligible completion event, but policy feedback arrives on decision 2.
			{toolCalls: []api.ToolCall{{ID: "tc-p1", Name: "update_progress", Args: map[string]any{
				"update": []any{map[string]any{"id": "p1", "state": "done"}},
			}}}},
			// Decision 2: policy feedback directs this turn -> cue suppressed and event expired.
			// Close p2 -> triggers a fresh event for decision 3 (still 2 pending).
			{toolCalls: []api.ToolCall{{ID: "tc-p2", Name: "update_progress", Args: map[string]any{
				"update": []any{map[string]any{"id": "p2", "state": "done"}},
			}}}},
			// Decision 3: ordinary decision -> PLAN_OUTCOME_COVERAGE MUST still be delivered!
			{content: "Continuing."},
		}
		h := newCompletionCueHarness(t, true, steps)
		h.loop.Inbox.Deps.TakePolicyFeedback = func(_ context.Context, _ string) ([]api.Message, error) {
			if len(h.llm.requests) == 2 && policyFeedbackOnce {
				policyFeedbackOnce = false
				return []api.Message{{
					ID:           "pf-1",
					Role:         api.MessageRoleSystem,
					Content:      "Structured pending-action remedy",
					Origin:       api.MessageOriginHost,
					Authority:    api.ContentAuthoritySystem,
					TrustTier:    api.ContentTrustTierTrusted,
					Kind:         api.MessageKindCoordinatorGuidance,
					HostSignalID: api.HostSignalPolicyFeedback,
					Visibility:   api.MessageVisibilityInternal,
				}}, nil
			}
			return nil, nil
		}

		_, err := h.loop.Run(ctx, promptloop.PromptRunInput{
			SessionID: h.sess.ID,
			Session:   h.sess,
			History:   intentHistory("u-sup-1", "Complete four items"),
			ProfileID: "coordinator",
			ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID}},
		})
		testutil.FailErr(t, "loop.Run", err)
		got := cueCodesInRequests(h.llm.requests)
		if len(got) != 4 {
			t.Fatalf("expected 4 requests, got %d (%v)", len(got), got)
		}
		if got[2] != "" {
			t.Fatalf("decision 2 with structured policy feedback must suppress cue, got %q", got[2])
		}
		if got[3] != completioncue.CodeOutcomeCoverage {
			t.Fatalf("decision 3 must still deliver %q because suppressed decision 2 must not mark delivered, got %q",
				completioncue.CodeOutcomeCoverage, got[3])
		}
	})

	t.Run("citation repair path emits no completion cue", func(t *testing.T) {
		steps := []scriptedStep{
			{toolCalls: []api.ToolCall{{ID: "tc-seed", Name: "update_progress", Args: progressSeedArgs("P1", "P2", "P3")}}},
			{toolCalls: []api.ToolCall{{ID: "tc-p1", Name: "update_progress", Args: map[string]any{
				"update": []any{map[string]any{"id": "p1", "state": "done"}},
			}}}},
			{content: "[cite: c1 => read#1]"},
		}
		h := newCompletionCueHarness(t, true, steps)
		h.loop.Closeout.Deps.CloseoutStallState = func(_ context.Context, _ string) guidance.RetainedCloseout {
			return guidance.RetainedCloseout{Active: true, CitationRepair: true}
		}
		_, err := h.loop.Run(ctx, promptloop.PromptRunInput{
			SessionID: h.sess.ID,
			Session:   h.sess,
			History:   intentHistory("u-cite-1", "Repair citations"),
			ProfileID: "coordinator",
			ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID}},
		})
		testutil.FailErr(t, "loop.Run", err)
		for i, code := range cueCodesInRequests(h.llm.requests) {
			if code != "" {
				t.Fatalf("citation repair request %d emitted cue %q", i, code)
			}
		}
	})
}

func TestCompletionCueNonActionablePathsEmitNoCue(t *testing.T) {
	ctx := t.Context()

	t.Run("child session emits no cue", func(t *testing.T) {
		steps := []scriptedStep{
			{toolCalls: []api.ToolCall{{ID: "tc-seed", Name: "update_progress", Args: progressSeedArgs("P1", "P2")}}},
			{toolCalls: []api.ToolCall{{ID: "tc-p1", Name: "update_progress", Args: map[string]any{
				"update": []any{map[string]any{"id": "p1", "state": "done"}},
			}}}},
			{content: "Done."},
		}
		h := newCompletionCueHarness(t, true, steps)
		h.sess.ParentSessionID = "parent-sess"
		_, err := h.loop.Run(ctx, promptloop.PromptRunInput{
			SessionID: h.sess.ID,
			Session:   h.sess,
			History:   intentHistory("u-child-1", "Child task"),
			ProfileID: "coordinator",
			ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID}},
		})
		testutil.FailErr(t, "loop.Run", err)
		for i, code := range cueCodesInRequests(h.llm.requests) {
			if code != "" {
				t.Fatalf("child session request %d emitted cue %q", i, code)
			}
		}
	})

	t.Run("forced closeout prose turn emits no cue", func(t *testing.T) {
		steps := []scriptedStep{
			{toolCalls: []api.ToolCall{{ID: "tc-seed", Name: "update_progress", Args: progressSeedArgs("P1", "P2")}}},
			{toolCalls: []api.ToolCall{{ID: "tc-p1", Name: "update_progress", Args: map[string]any{
				"update": []any{map[string]any{"id": "p1", "state": "done"}},
			}}}},
			{content: "Forced closeout."},
		}
		h := newCompletionCueHarness(t, true, steps)
		h.loop.Context.Deps.Limits = loopTestLimits(2) // Iteration 2 (third call) is proseFinish with ToolUseForbidden.
		_, err := h.loop.Run(ctx, promptloop.PromptRunInput{
			SessionID: h.sess.ID,
			Session:   h.sess,
			History:   intentHistory("u-force-1", "Force closeout"),
			ProfileID: "coordinator",
			ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID}},
		})
		testutil.FailErr(t, "loop.Run", err)
		if len(h.llm.requests) != 3 {
			t.Fatalf("expected 3 requests, got %d", len(h.llm.requests))
		}
		if h.llm.requests[2].ToolUse != modelcall.ToolUseForbidden {
			t.Fatalf("final request ToolUse = %v, want ToolUseForbidden", h.llm.requests[2].ToolUse)
		}
		if code := cueCodesInRequests(h.llm.requests)[2]; code != "" {
			t.Fatalf("forced closeout request emitted cue %q", code)
		}
		// Ensure tool+text notes or trailing messages never leak retrospective questions.
		for _, m := range h.llm.requests[2].Messages {
			if strings.Contains(m.Content, "Which planned outcomes does the evidence so far support?") {
				t.Fatalf("legacy retrospective question leaked into request: %q", m.Content)
			}
		}
	})
}

func TestDC06ProviderSerializedBudgetMeasurement(t *testing.T) {
	measure := func(name string, req modelcall.CompletionRequest) (proseBytes, dynamicBytes, schemaBytes, totalWireBytes, estTokens int, tiers []api.PromptCacheTier) {
		var bps []providerwire.PromptCacheBreakpoint
		historyIdx := -1
		for i, m := range req.Messages {
			if m.PromptCacheBreakpoint != api.PromptCacheTierNone {
				bps = append(bps, providerwire.PromptCacheBreakpoint{Index: i, Tier: m.PromptCacheBreakpoint})
				tiers = append(tiers, m.PromptCacheBreakpoint)
				if m.PromptCacheBreakpoint == api.PromptCacheTierHistory {
					historyIdx = i
				}
			}
		}
		for i, m := range req.Messages {
			n := len(m.Content)
			if historyIdx >= 0 && i > historyIdx {
				dynamicBytes += n
			} else if m.Role == api.MessageRoleSystem {
				proseBytes += n
			} else {
				dynamicBytes += n
			}
		}
		sysBlocks, wireMsgs := anthropic.ProjectMessages(req.Messages, bps, false, "sess-measure", "anthropic", "claude-sonnet-4-5")
		wireTools := anthropic.ProjectTools(req.Tools)
		schemaJSON, err := json.Marshal(wireTools)
		testutil.FailErr(t, "marshal wire tools", err)
		schemaBytes = len(schemaJSON)
		fullJSON, err := json.Marshal(map[string]any{
			"system":   sysBlocks,
			"messages": wireMsgs,
			"tools":    wireTools,
		})
		testutil.FailErr(t, "marshal full wire request", err)
		totalWireBytes = len(fullJSON)
		estTokens = compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(req.Messages))
		t.Logf("branch=%s prose=%dB dynamic=%dB schema=%dB total_wire=%dB est_tokens=%d cache_tiers=%v",
			name, proseBytes, dynamicBytes, schemaBytes, totalWireBytes, estTokens, tiers)
		return
	}

	baseTools := []tools.ToolMeta{
		{Name: "update_progress", Description: "Update progress checklist", ArgsSchema: map[string]any{"type": "object"}},
		{Name: "instruct_worker", Description: "Send instructions to worker", ArgsSchema: map[string]any{"type": "object"}},
		{Name: "wait", Description: "Wait for condition", ArgsSchema: map[string]any{"type": "object"}},
	}
	standingMsg := api.Message{
		ID:                    "sys-standing",
		Role:                  api.MessageRoleSystem,
		Content:               "Reconcile progress. Continue open work. Answer when settled.",
		Origin:                api.MessageOriginHost,
		Authority:             api.ContentAuthoritySystem,
		TrustTier:             api.ContentTrustTierTrusted,
		PromptCacheBreakpoint: api.PromptCacheTierStanding,
	}
	turnStateMsg := api.Message{
		ID:        hostmarker.TurnStateBlockID,
		Role:      api.MessageRoleSystem,
		Content:   "Current progress snapshot:\n- p1: done\n- p2: pending",
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierTrusted,
	}
	boardMsg := api.Message{
		ID:        hostmarker.BoardBlockID,
		Role:      api.MessageRoleSystem,
		Content:   "## Pack board (host)",
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierTrusted,
	}
	kickWithData := api.Message{
		ID:           "kick-hist",
		Role:         api.MessageRoleUser,
		Origin:       api.MessageOriginHost,
		Authority:    api.ContentAuthoritySystem,
		TrustTier:    api.ContentTrustTierTrusted,
		Kind:         api.MessageKindHostKick,
		HostSignalID: "worker.task.finished",
		Visibility:   api.MessageVisibilityInternal,
		Content:      "Worker task finished — instruction wrapper\n\nWorker `scout` finished (partial), handle `r-1`.",
		ContentParts: []api.MessageContentPart{
			{
				Content:   "Worker task finished — instruction wrapper",
				Origin:    api.MessageOriginHost,
				Authority: api.ContentAuthoritySystem,
				TrustTier: api.ContentTrustTierTrusted,
				Source:    api.ContentSourceKickInstruction,
			},
			{
				Content:   "Worker `scout` finished (partial), handle `r-1`.",
				Origin:    api.MessageOriginHost,
				Authority: api.ContentAuthorityNone,
				TrustTier: api.ContentTrustTierTrusted,
				Source:    api.ContentSourceWorkerResultData,
			},
		},
	}

	// Branch 1: fresh kick (before assistant turn).
	freshHistory := api.FilterProviderPromptHistory([]api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Content: "Verify cards"},
		kickWithData,
	})
	freshHistory[len(freshHistory)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
	_, freshDyn, _, freshWire, _, freshTiers := measure("fresh_kick", modelcall.CompletionRequest{
		Messages: append(append([]api.Message{standingMsg}, freshHistory...), turnStateMsg, boardMsg),
		Tools:    baseTools,
		ToolUse:  modelcall.ToolUseAllowed,
	})

	// Branch 2: historical kick (after assistant turn — instruction expired, evidence retained).
	histHistory := api.FilterProviderPromptHistory([]api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Content: "Verify cards"},
		kickWithData,
		{ID: "a1", Role: api.MessageRoleAssistant, Content: "Acknowledged."},
	})
	histHistory[len(histHistory)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
	_, _, _, histWire, _, histTiers := measure("historical_kick", modelcall.CompletionRequest{
		Messages: append(append([]api.Message{standingMsg}, histHistory...), turnStateMsg, boardMsg),
		Tools:    baseTools,
		ToolUse:  modelcall.ToolUseAllowed,
	})

	// Branch 3: forced closeout (no tools).
	_, _, noToolSchema, _, _, _ := measure("forced_closeout_no_tools", modelcall.CompletionRequest{
		Messages: append(append([]api.Message{standingMsg}, histHistory...), turnStateMsg, boardMsg),
		Tools:    nil,
		ToolUse:  modelcall.ToolUseForbidden,
	})

	if freshDyn == 0 || freshWire == 0 || histWire == 0 {
		t.Fatalf("expected non-zero measured wire bytes")
	}
	if len(freshTiers) != 2 || len(histTiers) != 2 {
		t.Fatalf("expected standing+history cache tiers, got fresh=%v hist=%v", freshTiers, histTiers)
	}
	if noToolSchema != 2 { // "[]" in JSON
		t.Fatalf("expected empty tools schema on no-tools branch, got %d bytes", noToolSchema)
	}
}
