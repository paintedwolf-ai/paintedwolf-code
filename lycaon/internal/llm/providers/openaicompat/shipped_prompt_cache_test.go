package openaicompat

import (
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
)

// shippedPromptCache returns the prompt-cache policy the provider kind
// catalog gives kind and installs the catalog's model rules, so encoding
// tests exercise the policy that ships.
func shippedPromptCache(t *testing.T, kind string) providerprofile.PromptCachePolicy {
	t.Helper()
	data, err := config.Read(config.Providers)
	if err != nil {
		t.Fatalf("read provider kind catalog: %v", err)
	}
	var catalog struct {
		Profiles  map[string]providerprofile.PromptCachePolicy `yaml:"prompt_cache_profiles"`
		Rules     []providerprofile.PromptCacheRule            `yaml:"model_prompt_cache"`
		Providers []struct {
			Kind      string `yaml:"kind"`
			Profile   string `yaml:"prompt_cache_profile"`
			Namespace string `yaml:"model_id_namespace"`
		} `yaml:"providers"`
	}
	if err := yaml.Unmarshal(data, &catalog); err != nil {
		t.Fatalf("parse provider kind catalog: %v", err)
	}
	if err := providerprofile.ValidatePromptCache(catalog.Profiles, catalog.Rules); err != nil {
		t.Fatalf("validate prompt cache: %v", err)
	}
	prevCatalog := providerprofile.ActiveCatalogRules()
	providerprofile.PublishCatalogRules(nil, nil, nil, catalog.Rules)
	t.Cleanup(func() { providerprofile.PublishCatalogSnapshot(prevCatalog) })
	for _, p := range catalog.Providers {
		if p.Kind == kind {
			policy := catalog.Profiles[p.Profile]
			policy.Profile = p.Profile
			if ns, ok := providerkind.ParseModelIDNamespace(p.Namespace); ok {
				policy.ModelIDNamespace = ns
			}
			return policy
		}
	}
	t.Fatalf("no provider kind %q", kind)
	return providerprofile.PromptCachePolicy{}
}
