package promptcachesim_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
	sim "github.com/lycaon/lycaon/test/promptcachesim"
)

// bedrockRegionPrefixes are the regional inference-profile spellings of a
// Bedrock model id.
var bedrockRegionPrefixes = []string{"", "us.", "eu."}

// The bridge facts the catalog declares for every model it names on an
// explicit-breakpoint route must equal what the provider documents, as the
// simulator states it. Each route is checked against the models its profile's
// rules name, resolved by the catalog's own first-match rule.
func TestCatalogBridgeFactsMatchDocumentedCacheBounds(t *testing.T) {
	cfg, err := llm.LoadProviderConfig()
	testutil.FailErr(t, "load provider catalog", err)
	providerprofile.PublishCatalogRules(nil, nil, nil, cfg.ModelPromptCache)
	t.Cleanup(func() { providerprofile.PublishCatalogRules(nil, nil, nil, nil) })

	checked := 0
	for _, entry := range cfg.Providers {
		grammar, prefixes := sim.GrammarOpenAIChat, []string{""}
		switch entry.Kind {
		case "anthropic":
			grammar = sim.GrammarAnthropicMessages
		case "bedrock":
			grammar, prefixes = sim.GrammarBedrockConverse, bedrockRegionPrefixes
		}
		var models []string
		for _, rule := range cfg.ModelPromptCache {
			if !slices.Contains(rule.Profiles, entry.PromptCacheProfile) {
				continue
			}
			for _, named := range slices.Concat(rule.Match, rule.Exact) {
				for _, prefix := range prefixes {
					models = append(models, prefix+named)
				}
			}
		}
		for _, model := range models {
			policy := entry.PromptCache.ForModel(model)
			if policy.Mode != providerprofile.PromptCacheExplicitBreakpoints {
				continue
			}
			checked++
			got := policy.Bridge
			want := sim.ResolveProfile(entry.PromptCache, grammar, model)
			if got.MaxSlots != want.MaxSlots || got.Lookback != want.LookbackLimit || got.CollapseToolRuns != want.CollapseLikeToolRuns {
				t.Errorf("%s/%s bridge slots=%d lookback=%d collapse=%v, documented slots=%d lookback=%d collapse=%v",
					entry.ID, model, got.MaxSlots, got.Lookback, got.CollapseToolRuns,
					want.MaxSlots, want.LookbackLimit, want.CollapseLikeToolRuns)
			}
			if got.MinPrefixTokens.Tokens != want.Bounds.MinEligible || got.MaxPrefixTokens != want.Bounds.MaxEligible {
				t.Errorf("%s/%s bridge prefix bounds [%d, %d], documented [%d, %d]",
					entry.ID, model, got.MinPrefixTokens.Tokens, got.MaxPrefixTokens, want.Bounds.MinEligible, want.Bounds.MaxEligible)
			}
		}
	}
	if checked == 0 {
		t.Fatal("the shipped catalog names no model on an explicit-breakpoint route")
	}
}
