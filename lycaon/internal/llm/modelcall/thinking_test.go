package modelcall

import (
	"testing"

	"github.com/lycaon/lycaon/internal/tools"
)

func TestReasoningPolicyConsistentAcrossAgentTurns(t *testing.T) {
	for _, req := range []CompletionRequest{
		{},
		{Tools: []tools.ToolMeta{{Name: "read"}}},
		{Debug: RequestDebug{ParentSessionID: "parent"}},
		{Tools: []tools.ToolMeta{{Name: "edit"}}, Debug: RequestDebug{ParentSessionID: "parent"}},
	} {
		if got := ResolveThinkLevel(req, "", false); got != ThinkMedium {
			t.Fatalf("agent reasoning = %v, want medium", got)
		}
	}
}

func TestReasoningPolicyExplicitExceptions(t *testing.T) {
	for _, tc := range []struct {
		req      CompletionRequest
		override string
		strict   bool
		want     ThinkLevel
	}{
		{CompletionRequest{Composition: CompositionHostUtility}, "", false, ThinkOff},
		{CompletionRequest{Think: ThinkOff}, "high", false, ThinkOff},
		{CompletionRequest{Think: ThinkHigh}, "low", false, ThinkHigh},
		{CompletionRequest{}, "low", false, ThinkLow},
		{CompletionRequest{Think: ThinkHigh}, "high", true, ThinkOff},
	} {
		if got := ResolveThinkLevel(tc.req, tc.override, tc.strict); got != tc.want {
			t.Fatalf("reasoning = %v, want %v", got, tc.want)
		}
	}
}

func TestThinkingTypePreservesEnabledEffort(t *testing.T) {
	for _, level := range []ThinkLevel{ThinkLow, ThinkMedium, ThinkHigh} {
		typ, send := level.ThinkingTypeValue()
		if !send || typ != "enabled" {
			t.Fatalf("level %v disabled reasoning: %q %v", level, typ, send)
		}
	}
	typ, send := ThinkOff.ThinkingTypeValue()
	if !send || typ != "disabled" {
		t.Fatal("explicit off was lost")
	}
}

// Context fitting lowers a conversation's output limit as its input grows; the
// bounded thinking budget, part of the provider's cache key, must stay valid
// and change only at a logarithmic number of limits along that descent.
func TestBoundedThinkingBudgetStaysValidAndStableAsOutputLimitFalls(t *testing.T) {
	const highest = 1 << 18
	for _, level := range []ThinkLevel{ThinkLow, ThinkMedium, ThinkHigh} {
		for name, resolve := range map[string]func() (int, bool){"anthropic": level.AnthropicBudget, "gemini": level.GeminiThinkingBudget} {
			requested, on := resolve()
			if !on {
				t.Fatalf("%s level %d has no budget", name, level)
			}
			changes, previous := 0, -1
			for limit := highest; limit >= 1; limit-- {
				budget, on := BoundedThinkingBudget(requested, CompletionRequest{MaxTokens: limit})
				if !on {
					if limit >= 2048 {
						t.Fatalf("%s level %d: thinking disabled at output limit %d", name, level, limit)
					}
					continue
				}
				if budget < 1024 || budget >= limit || budget > requested {
					t.Fatalf("%s level %d: budget %d invalid for output limit %d (requested %d)", name, level, budget, limit, requested)
				}
				if budget < requested && 4*budget <= limit-4 {
					t.Fatalf("%s level %d: budget %d leaves reasoning under a quarter of output limit %d", name, level, budget, limit)
				}
				if previous >= 0 && budget != previous {
					changes++
				}
				previous = budget
			}
			if changes > 5 {
				t.Fatalf("%s level %d: budget changed %d times along one descent", name, level, changes)
			}
		}
	}
}
