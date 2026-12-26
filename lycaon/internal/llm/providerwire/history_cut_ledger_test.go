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
