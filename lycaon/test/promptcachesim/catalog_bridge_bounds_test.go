package promptcachesim_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
	sim "github.com/lycaon/lycaon/test/promptcachesim"
)

// documentedClaudeModels are the model IDs the providers' prompt-caching
// pages list, as each route spells them; Bedrock IDs are also tried under the
// regional inference-profile prefixes. Each route is checked only against the
// models it serves, as the catalog scopes them.
var documentedClaudeModels = []string{
	"claude-fable-5", "claude-fable-5-2", "claude-mythos-5", "claude-opus-5", "claude-opus-5-5",
	"claude-sonnet-5-5", "claude-haiku-5-5", "claude-opus-4-8", "claude-sonnet-5",
	"claude-sonnet-4-6", "claude-opus-4-1-20250805", "claude-opus-4-20250514",
	"claude-sonnet-4-20250514", "claude-mythos-preview", "claude-opus-4-7", "claude-opus-4-6",
	"claude-opus-4-5-20251101", "claude-haiku-4-5-20251001", "claude-unreleased-9",
}

var documentedBedrockClaudeModels = []string{
	"anthropic.claude-fable-5-2", "anthropic.claude-haiku-5-5", "anthropic.claude-sonnet-5-5",
	"anthropic.claude-opus-5-5", "anthropic.claude-fable-5", "anthropic.claude-mythos-5",
	"anthropic.claude-opus-5", "anthropic.claude-opus-4-8", "anthropic.claude-opus-4-7",
	"anthropic.claude-opus-4-6-v1", "anthropic.claude-opus-4-5-20251101-v1:0",
	"anthropic.claude-sonnet-5", "anthropic.claude-sonnet-4-6",
	"anthropic.claude-haiku-4-5-20251001-v1:0", "anthropic.claude-3-7-sonnet-20250219-v1:0",
	"anthropic.claude-unreleased-9",
}

var bedrockRegionPrefixes = []string{"", "us.", "eu."}

var documentedNovaModels = []string{"amazon.nova-pro-v1:0", "amazon.nova-lite-v1:0", "us.amazon.nova-micro-v1:0"}

// The bridge facts the catalog declares for every explicit-breakpoint route
// must equal what the provider documents, as the simulator states it.
func TestCatalogBridgeFactsMatchDocumentedCacheBounds(t *testing.T) {
	cfg, err := llm.LoadProviderConfig()
	testutil.FailErr(t, "load provider catalog", err)
	providerprofile.SetPromptCacheRules(cfg.ModelPromptCache)
	t.Cleanup(func() { providerprofile.SetPromptCacheRules(nil) })

	models := append([]string(nil), documentedClaudeModels...)
	for _, m := range documentedBedrockClaudeModels {
		for _, p := range bedrockRegionPrefixes {
			models = append(models, p+m)
		}
	}
	models = append(models, documentedNovaModels...)
	for _, rule := range cfg.ModelPromptCache {
		models = append(models, rule.Exact...)
	}
	slices.Sort(models)
	models = slices.Compact(models)

	// A model is served by the profiles whose rules name it most specifically:
	// the catalog writes a route's own model identifiers, so a Bedrock id such
	// as anthropic.claude-x belongs to the rule naming that whole id, not to a
	// rule naming claude-x. A model no rule names belongs to every route.
	servedBy := map[string][]string{}
	for _, model := range models {
		id := strings.ToLower(model)
		longest := 0
		for _, rule := range cfg.ModelPromptCache {
			named := 0
			for _, exact := range rule.Exact {
				if strings.ToLower(exact) == id {
					named = len(id)
				}
			}
			for _, sub := range rule.Match {
				if sub = strings.ToLower(sub); sub != "" && strings.Contains(id, sub) {
					named = max(named, len(sub))
				}
			}
			switch {
			case named > longest:
				longest, servedBy[model] = named, slices.Clone(rule.Profiles)
			case named > 0 && named == longest:
				servedBy[model] = append(servedBy[model], rule.Profiles...)
			}
		}
	}

	checked := 0
	for _, entry := range cfg.Providers {
		grammar := sim.GrammarOpenAIChat
		switch entry.Kind {
		case "anthropic":
			grammar = sim.GrammarAnthropicMessages
		case "bedrock":
			grammar = sim.GrammarBedrockConverse
		}
		for _, model := range models {
			if profiles := servedBy[model]; len(profiles) > 0 && !slices.Contains(profiles, entry.PromptCacheProfile) {
				continue
			}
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
		t.Fatal("the shipped catalog has no explicit-breakpoint route to check")
	}
}
