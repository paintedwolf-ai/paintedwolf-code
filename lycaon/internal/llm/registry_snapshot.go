package llm

import (
	"maps"
	"sort"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerauth"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/pkg/api"
)

// providerObservation records the last explicit connectivity outcome for a provider generation.
type providerObservation struct {
	AcceptedAt time.Time
	LastTest   *api.ProviderConnectionTest
}

func cloneProviderObservation(in providerObservation) providerObservation {
	out := providerObservation{AcceptedAt: in.AcceptedAt}
	if in.LastTest != nil {
		cp := *in.LastTest
		out.LastTest = &cp
	}
	return out
}

type providerReadiness struct {
	Configuration  providerauth.ConfigurationState
	Authentication providerauth.AuthenticationState
}

// providerRegistrySnapshot is the immutable resolution boundary read by live
// requests. Discovery and Settings mutations construct a complete replacement
// and publish it with one atomic pointer swap; readers never observe a provider
// while its model catalog is being rewritten.
type providerRegistrySnapshot struct {
	capacityLimits   map[string]int
	providers        map[string]modelcall.Provider
	entries          map[string]CatalogEntry
	credentialValues map[string]string
	credentialStored map[string]bool
	ids              []string
	defaultID        string
	configured       map[string]bool
	readiness        map[string]providerReadiness
	observations     map[string]providerObservation
	// generations counts rebuilds. A discovery result that started under an older
	// one is refused.
	generations map[string]uint64
	// identityRevisions changes only when the provider's address or credential
	// does. A cached prompt prefix stays valid while it holds.
	identityRevisions map[string]uint64
	rules             *providerprofile.CatalogRules
}

type providerRegistrySnapshotInput struct {
	Providers         map[string]modelcall.Provider
	Entries           map[string]CatalogEntry
	CredentialValues  map[string]string
	CredentialStored  map[string]bool
	DefaultID         string
	Configured        map[string]bool
	Readiness         map[string]providerReadiness
	Observations      map[string]providerObservation
	Generations       map[string]uint64
	IdentityRevisions map[string]uint64
	Rules             *providerprofile.CatalogRules
}

func newProviderRegistrySnapshot(input providerRegistrySnapshotInput) *providerRegistrySnapshot {
	providers := make(map[string]modelcall.Provider, len(input.Providers))
	ids := make([]string, 0, len(input.Providers))
	for id, provider := range input.Providers {
		providers[id] = provider
		ids = append(ids, id)
	}
	sort.Strings(ids)
	entries := make(map[string]CatalogEntry, len(input.Entries))
	for id, entry := range input.Entries {
		if _, exists := providers[id]; exists {
			entries[id] = cloneCatalogEntry(entry)
		}
	}
	credentialStored := make(map[string]bool, len(input.CredentialStored))
	for id, stored := range input.CredentialStored {
		if _, exists := providers[id]; exists {
			credentialStored[id] = stored
		}
	}
	credentialValues := make(map[string]string, len(input.CredentialValues))
	for id, value := range input.CredentialValues {
		if _, exists := providers[id]; exists {
			credentialValues[id] = value
		}
	}
	configured := make(map[string]bool, len(input.Configured))
	for id, ready := range input.Configured {
		if _, exists := providers[id]; exists {
			configured[id] = ready
		}
	}
	observations := make(map[string]providerObservation)
	for id, observation := range input.Observations {
		if _, exists := providers[id]; exists {
			observations[id] = cloneProviderObservation(observation)
		}
	}
	generations := make(map[string]uint64, len(providers))
	for id, gen := range input.Generations {
		if _, exists := providers[id]; exists {
			generations[id] = gen
		}
	}
	identityRevisions := make(map[string]uint64, len(providers))
	for id, revision := range input.IdentityRevisions {
		if _, exists := providers[id]; exists {
			identityRevisions[id] = revision
		}
	}
	readiness := make(map[string]providerReadiness, len(input.Readiness))
	for id, state := range input.Readiness {
		if _, exists := providers[id]; exists {
			readiness[id] = state
		}
	}
	limits := make(map[string]int)
	for id, p := range providers {
		prof := p.Profile()
		limit := 0
		switch {
		case prof.Discovery == providerprofile.DiscoveryLiteLLM:
			limit = 3
		case prof.UtilitySingleFlight || prof.Local:
			limit = 1
		}
		if value := entries[id].MaxConcurrentRequests; value != nil {
			limit = *value
		}
		if prof.Discovery == providerprofile.DiscoveryNativeGeneration {
			limit = 1
		}
		group := modelcall.CapacityKey(p)
		if limit > 0 && (limits[group] == 0 || limit < limits[group]) {
			limits[group] = limit
		}
	}
	return &providerRegistrySnapshot{
		capacityLimits: limits, providers: providers, entries: entries, credentialValues: credentialValues,
		credentialStored: credentialStored,
		ids:              ids, defaultID: input.DefaultID,
		configured: configured, readiness: readiness, observations: observations, generations: generations,
		identityRevisions: identityRevisions, rules: input.Rules,
	}
}

func (s *providerRegistrySnapshot) cloneCredentialValues() map[string]string {
	out := make(map[string]string, len(s.credentialValues))
	for id, value := range s.credentialValues {
		out[id] = value
	}
	return out
}

func (s *providerRegistrySnapshot) cloneEntries() map[string]CatalogEntry {
	out := make(map[string]CatalogEntry, len(s.entries))
	for id, entry := range s.entries {
		out[id] = cloneCatalogEntry(entry)
	}
	return out
}

func (s *providerRegistrySnapshot) cloneCredentialStored() map[string]bool {
	out := make(map[string]bool, len(s.credentialStored))
	for id, stored := range s.credentialStored {
		out[id] = stored
	}
	return out
}

func (s *providerRegistrySnapshot) cloneReadiness() map[string]providerReadiness {
	out := make(map[string]providerReadiness, len(s.readiness))
	for id, state := range s.readiness {
		out[id] = state
	}
	return out
}

func (s *providerRegistrySnapshot) cloneConfigured() map[string]bool {
	out := make(map[string]bool, len(s.configured))
	for id, ready := range s.configured {
		out[id] = ready
	}
	return out
}

func (s *providerRegistrySnapshot) cloneObservations() map[string]providerObservation {
	out := make(map[string]providerObservation, len(s.observations))
	for id, observation := range s.observations {
		out[id] = cloneProviderObservation(observation)
	}
	return out
}

func (s *providerRegistrySnapshot) cloneGenerations() map[string]uint64 {
	out := make(map[string]uint64, len(s.generations))
	for id, gen := range s.generations {
		out[id] = gen
	}
	return out
}

func (s *providerRegistrySnapshot) cloneIdentityRevisions() map[string]uint64 {
	return maps.Clone(s.identityRevisions)
}

func (s *providerRegistrySnapshot) cloneProviders() map[string]modelcall.Provider {
	out := make(map[string]modelcall.Provider, len(s.providers))
	for id, provider := range s.providers {
		out[id] = provider
	}
	return out
}
