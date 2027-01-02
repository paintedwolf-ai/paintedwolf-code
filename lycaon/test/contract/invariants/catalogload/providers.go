package catalogload

import (
	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const providersFile = "lycaon/config/" + string(config.Providers)

func providerConfig(r *invariants.Run) *llm.ProviderConfig {
	return invariants.FamilyPart(r.Corpus, "provider config", func() (*llm.ProviderConfig, error) {
		var cfg llm.ProviderConfig
		return &cfg, config.DecodeYAML(r.Bytes(providersFile), &cfg)
	})
}

// retryPolicy is the policy a provider states inline or through a profile.
func retryPolicy(cfg *llm.ProviderConfig, p llm.ProviderEntry) providerretry.ProviderHTTPRetry {
	if p.HTTPRetryOverride != nil {
		return *p.HTTPRetryOverride
	}
	return cfg.HTTPRetryProfiles[p.HTTPRetryProfile].HTTPRetry
}

var providers = []invariants.Invariant{{
	Name:    "bundled-providers-ship-kind-templates",
	Claim:   "Each provider template must declare its intended kind and leave model discovery to the provider.",
	Anchors: []invariants.Anchor{invariants.Func("internal/llm", "LoadProviderConfig")},
	Check: func(r *invariants.Run) {
		entries := providerConfig(r).Providers
		r.Expect(len(entries), "shipped providers")
		rows := invariants.YAML(r, providersFile).Child(r, "providers")
		for i, p := range entries {
			if len(p.Models) != 0 {
				r.ReportInput(snib.InputSite{File: providersFile, Line: rows.Node.Content[i].Line, Key: p.ID}, invariants.ID{Call: "check", Finding: "violation", Key: p.ID}, "provider %s ships %d models; models come from live discovery", p.ID, len(p.Models))
			}
		}
	},
}, {
	Name:    "bundled-providers-declare-http-retry",
	Claim:   "Bundled providers must declare a valid bounded HTTP retry policy.",
	Anchors: []invariants.Anchor{invariants.Func("internal/llm/providerretry", "ValidateHTTPRetry")},
	Check: func(r *invariants.Run) {
		cfg := providerConfig(r)
		r.Expect(len(cfg.Providers), "shipped providers")
		rows := invariants.YAML(r, providersFile).Child(r, "providers")
		for i, p := range cfg.Providers {
			site := snib.InputSite{File: providersFile, Line: rows.Node.Content[i].Line, Key: p.ID}
			policy := retryPolicy(cfg, p)
			if policy.IsZero() || policy.Capacity == nil {
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "provider %s needs http_retry with a capacity policy", p.ID)
				continue
			}
			if err := providerretry.ValidateHTTPRetry(policy); err != nil {
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "provider %s: %v", p.ID, err)
			}
			for _, status := range policy.Statuses {
				if status == 503 || status == 529 {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "provider %s: HTTP %d belongs on http_retry.capacity", p.ID, status)
				}
			}
		}
		if _, err := cfg.Capacity.Policy(); err != nil {
			r.ReportInput(snib.InputSite{File: providersFile, Line: invariants.YAML(r, providersFile).Child(r, "provider_capacity").Node.Line, Key: "provider_capacity"}, invariants.ID{Call: "check", Finding: "violation", Key: "provider_capacity"}, "provider_capacity: %v", err)
		}
	},
}}
