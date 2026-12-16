package providerwire

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
	sim "github.com/lycaon/lycaon/test/promptcachesim"
)

// documentedCacheModels names models whose cache rules the provider
// documentation states; each is tried under every route prefix.
var documentedCacheModels = []string{
	"claude-opus-4-6", "claude-opus-4.6", "claude-opus-4-5", "claude-haiku-4-5",
	"claude-sonnet-4-6", "claude-sonnet-4-5", "claude-sonnet-4", "claude-opus-4-1",
	"claude-3-7-sonnet-20250219", "claude-3-5-sonnet-20241022", "claude-3-5-haiku-20241022",
	"claude-unreleased-9",
}

var documentedRoutePrefixes = []string{"", "anthropic.", "us.anthropic.", "eu.anthropic."}

var documentedNovaModels = []string{"amazon.nova-pro-v1:0", "amazon.nova-lite-v1:0", "us.amazon.nova-micro-v1:0"}

// The prior-boundary bridge plans checkpoints with its own slot, lookback and
// eligibility rules; each must equal what the provider documents, as the
// simulator states it, for every explicit-breakpoint route the catalog ships.
func TestBridgeRulesMatchDocumentedCacheBounds(t *testing.T) {
	data, err := config.Read(config.Providers)
	testutil.FailErr(t, "read providers catalog", err)
	var cat struct {
		Profiles  map[string]providerprofile.PromptCachePolicy `yaml:"prompt_cache_profiles"`
		Rules     []providerprofile.PromptCacheRule            `yaml:"model_prompt_cache"`
		Providers []struct {
			ID      string `yaml:"id"`
			Kind    string `yaml:"kind"`
			Profile string `yaml:"prompt_cache_profile"`
		} `yaml:"providers"`
	}
	testutil.FailErr(t, "parse providers catalog", yaml.Unmarshal(data, &cat))
	providerprofile.SetPromptCacheRules(cat.Rules)
	t.Cleanup(func() { providerprofile.SetPromptCacheRules(nil) })

	var models []string
	for _, m := range documentedCacheModels {
		for _, p := range documentedRoutePrefixes {
			models = append(models, p+m)
		}
	}
	models = append(models, documentedNovaModels...)
	for _, rule := range cat.Rules {
		models = append(models, rule.Exact...)
		models = append(models, rule.Match...)
	}
	slices.Sort(models)
	models = slices.Compact(models)

	checked := 0
	for _, entry := range cat.Providers {
		base, ok := cat.Profiles[entry.Profile]
		if !ok {
			t.Fatalf("provider %q references unknown profile %q", entry.ID, entry.Profile)
		}
		base.Profile = entry.Profile
		grammar := sim.GrammarOpenAIChat
		switch entry.Kind {
		case "anthropic":
			grammar = sim.GrammarAnthropicMessages
		case "bedrock":
			grammar = sim.GrammarBedrockConverse
		}
		for _, model := range models {
			// The Anthropic API serves Claude only; Nova is a Bedrock model.
			if entry.Kind == "anthropic" && strings.Contains(model, "amazon.nova-") {
				continue
			}
			policy := base.ForModel(model)
			if policy.Mode != providerprofile.PromptCacheExplicitBreakpoints {
				continue
			}
			checked++
			got := explicitProfileBridgeRules(policy, model)
			want := sim.ResolveProfile(base, grammar, model)
			if got.MaxSlots != want.MaxSlots || got.LookbackLimit != want.LookbackLimit || got.CollapseLikeToolRuns != want.CollapseLikeToolRuns {
				t.Errorf("%s/%s bridge slots=%d lookback=%d collapse=%v, documented slots=%d lookback=%d collapse=%v",
					entry.ID, model, got.MaxSlots, got.LookbackLimit, got.CollapseLikeToolRuns,
					want.MaxSlots, want.LookbackLimit, want.CollapseLikeToolRuns)
			}
			if got.MinPrefixTokens != want.Bounds.MinEligible || got.MaxPrefixTokens != want.Bounds.MaxEligible {
				t.Errorf("%s/%s bridge prefix bounds [%d, %d], documented [%d, %d]",
					entry.ID, model, got.MinPrefixTokens, got.MaxPrefixTokens, want.Bounds.MinEligible, want.Bounds.MaxEligible)
			}
		}
	}
	if checked == 0 {
		t.Fatal("the shipped catalog has no explicit-breakpoint route to check")
	}
}
