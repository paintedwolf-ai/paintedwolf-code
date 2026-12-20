package wiring

import (
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
)

// CatalogPromptCachePolicy returns the shipped catalog's prompt-cache policy
// for profile resolved for model, with the catalog's model rules installed for
// the test, so bridge facts come from the catalog rather than the test.
func CatalogPromptCachePolicy(t testing.TB, profile, model string) providerprofile.PromptCachePolicy {
	t.Helper()
	cfg, err := llm.LoadProviderConfig()
	if err != nil {
		t.Fatalf("load provider catalog: %v", err)
	}
	policy, ok := cfg.PromptCacheProfiles[profile]
	if !ok {
		t.Fatalf("provider catalog has no prompt-cache profile %q", profile)
	}
	providerprofile.SetPromptCacheRules(cfg.ModelPromptCache)
	t.Cleanup(func() { providerprofile.SetPromptCacheRules(nil) })
	policy.Profile = profile
	return policy.ForModel(model)
}
