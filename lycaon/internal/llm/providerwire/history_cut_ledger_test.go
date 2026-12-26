package providerwire

import (
	"crypto/sha256"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromptCacheLedgerFailedSendDoesNotAdvanceHistoryBaseline(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	policy := providerprofile.PromptCachePolicy{
		Mode:      providerprofile.PromptCacheExplicitBreakpoints,
		ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
	}
	scope := observability.PromptCacheScope{
		SessionID:  "sess-history-fail",
		AgentID:    "coordinator",
		ProviderID: "anthropic",
		Model:      "claude-sonnet",
	}
	ledger := NewPromptCacheLedger()

	makeReq := func(gen int, sumID, sumBody string, ord int64, seq uint64) modelcall.CompletionRequest {
		sumDig := sha256.Sum256([]byte(sumBody))
		rowDig := sha256.Sum256([]byte("tail-row"))
		rev := "gen:1"
		if gen == 2 {
			rev = "gen:2"
		}
		return modelcall.CompletionRequest{
			Model: "claude-sonnet",
			Messages: []api.Message{
				{ID: "standing", Role: api.MessageRoleSystem, Content: "Standing.", PromptCacheBreakpoint: api.PromptCacheTierStanding},
				{ID: sumID, Role: api.MessageRoleAssistant, Content: sumBody, ContentParts: []api.MessageContentPart{{Source: api.ContentSourceCompactionSummary, Content: sumBody}}},
				{ID: "m-tail", Ord: ord, Role: api.MessageRoleUser, Content: "tail-row", PromptCacheBreakpoint: api.PromptCacheTierHistory},
			},
			Provenance: &modelcall.PromptProvenance{
				AgentID:     "coordinator",
				DispatchSeq: seq,
				AttemptID:   "att-" + sumID,
				Sources: []modelcall.PromptSourceEntry{
					{SourceID: "standing:standing", Tier: modelcall.PromptSourceTierStanding, RowKind: "system", ContentDigest: sha256.Sum256([]byte("standing")), MessageIndex: 0},
					{SourceID: "history:summary:" + sumID, Tier: modelcall.PromptSourceTierHistory, RowKind: "compaction_summary", Revision: rev, ContentDigest: sumDig, MessageIndex: 1},
					{SourceID: "history:ord:10", Tier: modelcall.PromptSourceTierHistory, RowKind: "user", OrdFrom: ord, OrdThrough: ord, Revision: rev, ContentDigest: rowDig, MessageIndex: 2},
				},
				History: modelcall.HistoryCutState{
					Present:           true,
					Key:               modelcall.HistoryCutKey{Generation: gen, Provider: "anthropic", Model: "claude-sonnet", Window: 131072},
					CoveredThroughOrd: int64(gen * 4),
					CoveredThroughID:  sumID,
					Summaries:         []modelcall.HistorySummaryState{{SourceID: "history:summary:" + sumID, Digest: sumDig}},
					RetainedDigests:   map[int64][sha256.Size]byte{ord: rowDig},
					LastRetainedOrd:   ord,
					MaxCanonicalOrd:   ord,
				},
			},
		}
	}

	okUsage := modelcall.TokenUsage{Present: true, PromptTokens: 600, CacheReadInputTokens: 200, CacheCreationInputTokens: 400}

	// 1. Succeeded send under gen 1 (summary-1) commits baseline.
	obs1 := ledger.Observe(scope, makeReq(1, "summary-1", "Summary gen 1", 10, 1), policy, okUsage, t0, t0.Add(time.Second), false)
	if err := ValidateBreakLedger(obs1); err != nil {
		t.Fatalf("send 1 failed validation: %v", err)
	}

	// 2. Failed send under gen 2 (summary-2) must NOT advance the history baseline.
	_ = ledger.Observe(scope, makeReq(2, "summary-2", "Summary gen 2", 10, 2), policy, modelcall.TokenUsage{}, t0.Add(5*time.Second), t0.Add(6*time.Second), true)

	// 3. Next succeeded send under gen 2 (summary-2) compares against gen 1,
	// attributes the summary replacement, and passes with zero unattributed edits.
	obs3 := ledger.Observe(scope, makeReq(2, "summary-2", "Summary gen 2", 10, 3), policy, okUsage, t0.Add(10*time.Second), t0.Add(11*time.Second), false)
	if obs3.UnattributedEdits != 0 {
		t.Fatalf("send 3 after failed gen-2 attempt had %d unattributed edits: %+v", obs3.UnattributedEdits, obs3.SemanticChanges)
	}
	if err := ValidateBreakLedger(obs3); err != nil {
		t.Fatalf("send 3 failed validation: %v", err)
	}
	if obs3.CutoffChange != modelcall.HistoryCutChangeViewChanged {
		t.Fatalf("send 3 CutoffChange = %q, want %q", obs3.CutoffChange, modelcall.HistoryCutChangeViewChanged)
	}
}

// After a successful send, the committed baseline drops ProcedureTools (keeping
// procedures out of standing comparisons) and retains the committed HistoryCutState:
// neither procedures alone nor an unchanged history explain a cache break.
func TestPromptCacheLedgerCommittedBaselineDropsProceduresAndKeepsHistory(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC)
	policy := providerprofile.PromptCachePolicy{
		Mode:      providerprofile.PromptCacheExplicitBreakpoints,
		ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
	}
	scope := observability.PromptCacheScope{
		SessionID:  "sess-standing-history-join",
		AgentID:    "coordinator",
		ProviderID: "anthropic",
		Model:      "claude-sonnet",
	}
	ledger := NewPromptCacheLedger()

	sumDig := sha256.Sum256([]byte("Summary gen 1"))
	rowDig := sha256.Sum256([]byte("tail-row"))
	makeReq := func(standingBody, tailBody string, seq uint64, procFn func([]string) []string) modelcall.CompletionRequest {
		return modelcall.CompletionRequest{
			Model: "claude-sonnet",
			Messages: []api.Message{
				{ID: "standing", Role: api.MessageRoleSystem, Content: standingBody, PromptCacheBreakpoint: api.PromptCacheTierStanding},
				{ID: "summary-1", Role: api.MessageRoleAssistant, Content: "Summary gen 1", ContentParts: []api.MessageContentPart{{Source: api.ContentSourceCompactionSummary, Content: "Summary gen 1"}}},
				{ID: "m-tail", Ord: 10, Role: api.MessageRoleUser, Content: tailBody, PromptCacheBreakpoint: api.PromptCacheTierHistory},
			},
			Provenance: &modelcall.PromptProvenance{
				AgentID:     "coordinator",
				DispatchSeq: seq,
				AttemptID:   "att-join",
				Sources: []modelcall.PromptSourceEntry{
					{SourceID: "standing:standing", Tier: modelcall.PromptSourceTierStanding, RowKind: "system", ContentDigest: sha256.Sum256([]byte(standingBody)), MessageIndex: 0},
					{SourceID: "history:summary:summary-1", Tier: modelcall.PromptSourceTierHistory, RowKind: "compaction_summary", Revision: "gen:1", ContentDigest: sumDig, MessageIndex: 1},
					{SourceID: "history:ord:10", Tier: modelcall.PromptSourceTierHistory, RowKind: "user", OrdFrom: 10, OrdThrough: 10, Revision: "gen:1", ContentDigest: sha256.Sum256([]byte(tailBody)), MessageIndex: 2},
				},
				Standing: modelcall.StandingState{
					SurfaceID:      "implement",
					ProcedureTools: procFn,
				},
				History: modelcall.HistoryCutState{
					Present:           true,
					Key:               modelcall.HistoryCutKey{Generation: 1, Provider: "anthropic", Model: "claude-sonnet", Window: 131072},
					CoveredThroughOrd: 4,
					CoveredThroughID:  "summary-1",
					Summaries:         []modelcall.HistorySummaryState{{SourceID: "history:summary:summary-1", Digest: sumDig}},
					RetainedDigests:   map[int64][sha256.Size]byte{10: rowDig},
					LastRetainedOrd:   10,
					MaxCanonicalOrd:   10,
				},
			},
		}
	}

	okUsage := modelcall.TokenUsage{Present: true, PromptTokens: 600, CacheReadInputTokens: 200, CacheCreationInputTokens: 400}
	procFn := func(tools []string) []string { return tools }

	// 1. Successful send commits both standing baseline (without ProcedureTools) and history baseline.
	obs1 := ledger.Observe(scope, makeReq("Standing v1.", "tail-row", 1, procFn), policy, okUsage, t0, t0.Add(time.Second), false)
	if err := ValidateBreakLedger(obs1); err != nil {
		t.Fatalf("send 1 failed validation: %v", err)
	}
	raw, ok := ledger.sessions.Load(promptCacheKey{
		sessionID:  scope.SessionID,
		agentID:    scope.AgentID,
		providerID: scope.ProviderID,
		model:      scope.Model,
	})
	if !ok {
		t.Fatal("baseline session state missing after successful send")
	}
	st := raw.(*promptCacheSessionStats)
	if st.standingState.ProcedureTools != nil {
		t.Fatal("committed standing baseline retained ProcedureTools; want nil from Baseline()")
	}
	if !st.historyState.Present || st.historyState.Key.Generation != 1 {
		t.Fatalf("committed history baseline = %+v, want Present=true Generation=1", st.historyState)
	}

	// 2. Subsequent send with mutated standing and tail content but no new activation
	// and unchanged HistoryCutState: neither procedures alone nor unchanged history explain the break.
	obs2 := ledger.Observe(scope, makeReq("Standing mutated.", "tail-row-mutated", 2, procFn), policy, okUsage, t0.Add(5*time.Second), t0.Add(6*time.Second), false)
	if obs2.UnattributedEdits == 0 {
		t.Fatalf("send 2 UnattributedEdits = 0, want > 0 when standing and tail mutate without activation or history cut change: %+v", obs2.SemanticChanges)
	}
	if obs2.CutoffChange != "" {
		t.Fatalf("send 2 CutoffChange = %q, want empty for unchanged history", obs2.CutoffChange)
	}
}
