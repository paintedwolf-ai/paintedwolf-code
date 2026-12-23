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
	return invariants.Part(r.Corpus, "provider config", func() (*llm.ProviderConfig, error) {
		return llm.ParseProviderConfig(r.Bytes(providersFile))
	})
}

var providers = []invariants.Invariant{{
	// The first-party providers ship as kind templates with no models;
	// models come from live discovery once a provider is configured.
	Name:    "bundled-providers-ship-kind-templates",
	Claim:   "Each provider template must declare its intended kind and leave model discovery to the provider.",
	Anchors: []invariants.Anchor{invariants.Func("internal/llm", "LoadProviderConfig")},
	Check: func(r *invariants.Run) {
		entries := providerConfig(r).Providers
		r.Expect(len(entries), "shipped providers")
		rows := invariants.YAML(r, providersFile).Child(r, "providers")
		for i, p := range entries {
			if len(p.Models) != 0 {
				r.ReportInput(snib.InputSite{File: providersFile, Line: rows.Node.Content[i].Line, Key: p.ID}, "provider %s ships %d models; models come from live discovery", p.ID, len(p.Models))
			}
		}
	},
}, {
	// Every provider declares a valid retry policy, with capacity statuses
	// on the capacity policy rather than the throttle list.
	Name:    "bundled-providers-declare-http-retry",
	Claim:   "Bundled providers must declare a valid bounded HTTP retry policy.",
	Anchors: []invariants.Anchor{invariants.Func("internal/llm/providerretry", "ValidateHTTPRetry")},
	Check: func(r *invariants.Run) {
		cfg := providerConfig(r)
		r.Expect(len(cfg.Providers), "shipped providers")
		rows := invariants.YAML(r, providersFile).Child(r, "providers")
		for i, p := range cfg.Providers {
			site := snib.InputSite{File: providersFile, Line: rows.Node.Content[i].Line, Key: p.ID}
			if p.HTTPRetry.IsZero() || p.HTTPRetry.Capacity == nil {
				r.ReportInput(site, "provider %s needs http_retry with a capacity policy", p.ID)
				continue
			}
			if err := providerretry.ValidateHTTPRetry(p.HTTPRetry); err != nil {
				r.ReportInput(site, "provider %s: %v", p.ID, err)
			}
			for _, status := range p.HTTPRetry.Statuses {
				if status == 503 || status == 529 {
					r.ReportInput(site, "provider %s: HTTP %d belongs on http_retry.capacity", p.ID, status)
				}
			}
		}
		if _, err := cfg.Capacity.Policy(); err != nil {
			r.ReportInput(snib.InputSite{File: providersFile, Line: invariants.YAML(r, providersFile).Child(r, "provider_capacity").Node.Line, Key: "provider_capacity"}, "provider_capacity: %v", err)
		}
	},
}}
