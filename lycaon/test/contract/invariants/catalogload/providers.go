package catalogload

import (
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

func providerConfig(r *invariants.Run) *llm.ProviderConfig {
	return invariants.Part(r.Corpus, "provider config", llm.LoadProviderConfig)
}

var providers = []invariants.Invariant{{
	// The first-party providers ship as kind templates with no models;
	// models come from live discovery once a provider is configured.
	Name:    "bundled-providers-ship-kind-templates",
	Claim:   "The first-party providers ship as kind templates with no models; models come from live discovery once a provider is configured.",
	Anchors: []invariants.Anchor{invariants.Func("internal/llm", "LoadProviderConfig")},
	Check: func(r *invariants.Run) {
		cfg := providerConfig(r)
		r.Expect(len(cfg.Providers), "shipped providers")
		for _, p := range cfg.Providers {
			if len(p.Models) != 0 {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "provider %s ships %d models; models come from live discovery", p.ID, len(p.Models))
			}
		}
	},
}, {
	// Every provider declares a valid retry policy, with capacity statuses
	// on the capacity policy rather than the throttle list.
	Name:    "bundled-providers-declare-http-retry",
	Claim:   "Every provider declares a valid retry policy, with capacity statuses on the capacity policy rather than the throttle list.",
	Anchors: []invariants.Anchor{invariants.Func("internal/llm/providerretry", "ValidateHTTPRetry")},
	Check: func(r *invariants.Run) {
		cfg := providerConfig(r)
		r.Expect(len(cfg.Providers), "shipped providers")
		for _, p := range cfg.Providers {
			if p.HTTPRetry.IsZero() || p.HTTPRetry.Capacity == nil {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "provider %s needs http_retry with a capacity policy", p.ID)
				continue
			}
			if err := providerretry.ValidateHTTPRetry(p.HTTPRetry); err != nil {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "provider %s: %v", p.ID, err)
			}
			for _, status := range p.HTTPRetry.Statuses {
				if status == 503 || status == 529 {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "provider %s: HTTP %d belongs on http_retry.capacity", p.ID, status)
				}
			}
		}
		if _, err := cfg.Capacity.Policy(); err != nil {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "provider_capacity: %v", err)
		}
	},
}}
