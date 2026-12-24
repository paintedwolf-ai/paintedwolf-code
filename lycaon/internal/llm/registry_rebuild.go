package llm

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerauth"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/pkg/api"
)

// ensureConfigured retries ambient credential resolution.
func (r *registryRouting) ensureConfigured(ctx context.Context, providerID string) (bool, error) {
	providerID = strings.TrimSpace(providerID)
	snapshot := r.snapshot.Load()
	if snapshot == nil {
		return false, &failure.ProviderNotConfiguredError{ProviderID: providerID}
	}
	if snapshot.configured[providerID] {
		return true, nil
	}
	entry, exists := snapshot.entries[providerID]
	if !exists {
		return false, &failure.ProviderNotConfiguredError{ProviderID: providerID}
	}
	if strings.TrimSpace(entry.AmbientAuth) == "" {
		return false, nil
	}

	r.mutationMu.Lock()
	defer r.mutationMu.Unlock()
	if r.closed.Load() {
		return false, context.Canceled
	}
	current := r.snapshot.Load()
	if current == nil {
		return false, &failure.ProviderNotConfiguredError{ProviderID: providerID}
	}
	if current.configured[providerID] {
		return true, nil
	}
	entry, exists = current.entries[providerID]
	if !exists {
		return false, &failure.ProviderNotConfiguredError{ProviderID: providerID}
	}
	key := r.resolveAPIKey(entry)
	state, ready := r.entryReadiness(ctx, entry, key)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	provider, buildErr := newProviderForEntry(ctx, entry, key, r.providerRetryPolicy(entry), r.cloudflareUsage, r.discoveryClient, r.localRuntime)
	if buildErr != nil {
		state = providerReadiness{Configuration: providerauth.ConfigurationInvalid, Authentication: providerauth.AuthenticationNotApplicable}
		ready = false
	}

	providers := current.cloneProviders()
	if provider != nil {
		closeProviderIdleConnections(providers[providerID])
		providers[providerID] = wrapProviderIfDebug(provider)
	}
	credentials := current.cloneCredentialValues()
	credentials[providerID] = key
	stored := current.cloneCredentialStored()
	stored[providerID] = key != ""
	configured := current.cloneConfigured()
	configured[providerID] = ready
	readiness := current.cloneReadiness()
	readiness[providerID] = state
	defaultID := current.defaultID
	if ready && !configured[defaultID] {
		defaultID = providerID
	}
	generations := current.cloneGenerations()
	generations[providerID]++
	identityRevisions := current.cloneIdentityRevisions()
	if providerIdentityChanged(current, providerID, entry, key, key != "", ready) {
		identityRevisions[providerID] = r.nextIdentityRevision()
	}
	r.publishSnapshot(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers: providers, Entries: current.cloneEntries(), CredentialValues: credentials,
		CredentialStored: stored, DefaultID: defaultID, Configured: configured, Readiness: readiness,
		Observations: current.cloneObservations(), Generations: generations,
		IdentityRevisions: identityRevisions, Rules: current.rules,
	}))
	r.InvalidateListCache()
	return ready, buildErr
}

func (r *registryRouting) rebuild(ctx context.Context, invalidateObservations ...string) error {
	r.mutationMu.Lock()
	defer r.mutationMu.Unlock()
	return r.rebuildLocked(ctx, invalidateObservations...)
}

func (r *registryRouting) rebuildLocked(ctx context.Context, invalidateObservations ...string) error {
	if r.closed.Load() {
		return context.Canceled
	}
	next := make(map[string]modelcall.Provider)
	entries := make(map[string]CatalogEntry)
	credentialValues := make(map[string]string)
	credentialStored := make(map[string]bool)
	configured := make(map[string]bool)
	readiness := make(map[string]providerReadiness)
	feedDoc, feedStatus, feedUsable := r.feedSnapshot()
	defaultID := ""
	catState := r.catalog.currentState()
	var catEntries []CatalogEntry
	if catState != nil && catState.entries != nil {
		catEntries = listCatalogEntries(catState.entries)
	}
	for _, entry := range catEntries {
		key := r.resolveAPIKey(entry)
		entries[entry.ID] = entry
		credentialValues[entry.ID] = key
		credentialStored[entry.ID] = key != ""
		state, ready := r.entryReadiness(ctx, entry, key)
		configured[entry.ID] = ready
		readiness[entry.ID] = state
		p, err := newProviderForEntry(ctx, entry, key, r.providerRetryPolicy(entry), r.cloudflareUsage, r.discoveryClient, r.localRuntime)
		if err != nil {
			configured[entry.ID] = false
			readiness[entry.ID] = providerReadiness{
				Configuration:  providerauth.ConfigurationInvalid,
				Authentication: providerauth.AuthenticationNotApplicable,
			}
			continue
		}
		if ready {
			effective := r.effectiveModelsForEntryLocked(
				ctx, entry, p, key, ready, feedDoc, feedStatus, feedUsable,
			)
			p = hydrateProviderModels(p, effective)
		}
		next[entry.ID] = wrapProviderIfDebug(p)
		if defaultID == "" && ready {
			defaultID = entry.ID
		}
	}
	if defaultID == "" {
		for _, entry := range r.catalog.List() {
			defaultID = entry.ID
			break
		}
	}
	observations := map[string]providerObservation{}
	generations := map[string]uint64{}
	identityRevisions := map[string]uint64{}
	var current *providerRegistrySnapshot
	if current = r.snapshot.Load(); current != nil {
		observations = current.cloneObservations()
		generations = current.cloneGenerations()
		identityRevisions = current.cloneIdentityRevisions()
		current.closeProviderConnections()
	}
	for id, entry := range entries {
		changed := current == nil ||
			providerIdentityChanged(current, id, entry, credentialValues[id], credentialStored[id], configured[id])
		named := slices.ContainsFunc(invalidateObservations, func(name string) bool { return strings.TrimSpace(name) == id })
		if changed {
			identityRevisions[id] = r.nextIdentityRevision()
		}
		if changed || named {
			delete(observations, id)
		}
		if changed || named || len(invalidateObservations) == 0 {
			generations[id]++
		}
	}
	var catRules *providerprofile.CatalogRules
	if catState != nil {
		catRules = catState.rules
	}
	r.publishSnapshot(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers: next, Entries: entries, CredentialValues: credentialValues,
		CredentialStored: credentialStored,
		DefaultID:        defaultID, Configured: configured, Readiness: readiness,
		Observations: observations, Generations: generations,
		IdentityRevisions: identityRevisions, Rules: catRules,
	}))
	// Publish the snapshot before advancing the cache generation.
	r.InvalidateListCache()
	return nil
}

// Reload refreshes catalog and rebuilds providers.
func (r *registryCatalog) Reload(ctx context.Context) error {
	return r.reload(ctx)
}

// ReloadProviderMutation rebuilds and invalidates one authentication observation.
func (r *registryCatalog) ReloadProviderMutation(ctx context.Context, providerID string) error {
	return r.reload(ctx, providerID)
}

func (r *registryCatalog) reload(ctx context.Context, invalidateObservations ...string) error {
	r.mutationMu.Lock()
	defer r.mutationMu.Unlock()
	if err := r.catalog.Reload(); err != nil {
		return err
	}
	if len(invalidateObservations) == 0 {
		r.discovery.InvalidateAll()
	} else {
		for _, providerID := range invalidateObservations {
			r.discovery.Invalidate(strings.TrimSpace(providerID))
		}
	}
	r.cloudflareUsage.InvalidateAll()
	return r.rebuildLocked(ctx, invalidateObservations...)
}

// Register adds a runtime provider (tests).
func (r *registryCatalog) Register(p modelcall.Provider) error {
	if p == nil || p.ID() == "" {
		return fmt.Errorf("invalid provider")
	}
	r.mutationMu.Lock()
	defer r.mutationMu.Unlock()
	current := r.snapshot.Load()
	next := map[string]modelcall.Provider{}
	observations := map[string]providerObservation{}
	defaultID := p.ID()
	if current != nil {
		next = current.cloneProviders()
		observations = current.cloneObservations()
		defaultID = current.defaultID
		if defaultID == "" {
			defaultID = p.ID()
		}
	}
	closeProviderIdleConnections(next[p.ID()])
	next[p.ID()] = wrapProviderIfDebug(p)
	configured := map[string]bool{p.ID(): true}
	readiness := map[string]providerReadiness{p.ID(): {Configuration: providerauth.ConfigurationValid, Authentication: providerauth.AuthenticationNotApplicable}}
	if current != nil {
		configured = current.cloneConfigured()
		configured[p.ID()] = true
		readiness = current.cloneReadiness()
		readiness[p.ID()] = providerReadiness{Configuration: providerauth.ConfigurationValid, Authentication: providerauth.AuthenticationNotApplicable}
	}
	entries := map[string]CatalogEntry{}
	credentialValues := map[string]string{}
	credentialStored := map[string]bool{}
	generations := map[string]uint64{}
	identityRevisions := map[string]uint64{}
	if current != nil {
		entries = current.cloneEntries()
		credentialValues = current.cloneCredentialValues()
		credentialStored = current.cloneCredentialStored()
		generations = current.cloneGenerations()
		identityRevisions = current.cloneIdentityRevisions()
	}
	var currentRules *providerprofile.CatalogRules
	if current != nil {
		currentRules = current.rules
	}
	generations[p.ID()]++
	identityRevisions[p.ID()] = r.nextIdentityRevision()
	r.publishSnapshot(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers: next, Entries: entries, CredentialValues: credentialValues,
		CredentialStored: credentialStored,
		DefaultID:        defaultID, Configured: configured, Readiness: readiness,
		Observations: observations, Generations: generations,
		IdentityRevisions: identityRevisions, Rules: currentRules,
	}))
	r.InvalidateListCache()
	return nil
}

func (r *registryCore) publishHydratedProviders(
	expected *providerRegistrySnapshot,
	modelsByProvider map[string][]modelinfo.Entry,
) {
	r.mutationMu.Lock()
	defer r.mutationMu.Unlock()
	current := r.snapshot.Load()
	if current == nil || current != expected {
		return
	}
	next := current.cloneProviders()
	for providerID, models := range modelsByProvider {
		p, ok := current.providers[providerID]
		if !ok {
			continue
		}
		next[providerID] = wrapProviderIfDebug(hydrateProviderModels(p, models))
	}
	r.publishSnapshot(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers: next, Entries: current.cloneEntries(), CredentialValues: current.cloneCredentialValues(),
		CredentialStored: current.cloneCredentialStored(),
		DefaultID:        current.defaultID, Configured: current.cloneConfigured(), Readiness: current.cloneReadiness(),
		Observations: current.cloneObservations(), Generations: current.cloneGenerations(),
		IdentityRevisions: current.cloneIdentityRevisions(), Rules: current.rules,
	}))
}

func (r *registryCore) publishConnectivityResult(
	expected *providerRegistrySnapshot,
	providerID string,
	models []modelinfo.Entry,
) bool {
	return r.publishObservationResult(expected, providerID, models, true)
}

func (r *registryCore) publishCatalogRefreshResult(
	expected *providerRegistrySnapshot,
	providerID string,
	models []modelinfo.Entry,
) bool {
	return r.publishObservationResult(expected, providerID, models, false)
}

func (r *registryCore) publishObservationResult(
	expected *providerRegistrySnapshot,
	providerID string,
	models []modelinfo.Entry,
	explicitTest bool,
) bool {
	r.mutationMu.Lock()
	defer r.mutationMu.Unlock()
	current := r.snapshot.Load()
	if !sameProviderGeneration(expected, current, providerID) {
		return false
	}
	next := current.cloneProviders()
	if p := current.providers[providerID]; p != nil {
		next[providerID] = wrapProviderIfDebug(hydrateProviderModels(p, models))
	}
	now := time.Now().UTC()
	observations := current.cloneObservations()
	obs := observations[providerID]
	obs.AcceptedAt = now
	if explicitTest {
		obs.LastTest = &api.ProviderConnectionTest{
			Status:    "passed",
			CheckedAt: now,
		}
	}
	observations[providerID] = obs
	r.publishSnapshot(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers: next, Entries: current.cloneEntries(), CredentialValues: current.cloneCredentialValues(),
		CredentialStored: current.cloneCredentialStored(),
		DefaultID:        current.defaultID, Configured: current.cloneConfigured(), Readiness: current.cloneReadiness(),
		Observations: observations, Generations: current.cloneGenerations(),
		IdentityRevisions: current.cloneIdentityRevisions(), Rules: current.rules,
	}))
	r.InvalidateListCache()
	return true
}

func (r *registryCore) recordConnectivityFailure(
	expected *providerRegistrySnapshot,
	providerID string,
	test api.ProviderConnectionTest,
) bool {
	r.mutationMu.Lock()
	defer r.mutationMu.Unlock()
	current := r.snapshot.Load()
	if !sameProviderGeneration(expected, current, providerID) {
		return false
	}
	observations := current.cloneObservations()
	cp := test
	observations[providerID] = providerObservation{LastTest: &cp}
	r.publishSnapshot(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers: current.cloneProviders(), Entries: current.cloneEntries(), CredentialValues: current.cloneCredentialValues(),
		CredentialStored: current.cloneCredentialStored(),
		DefaultID:        current.defaultID, Configured: current.cloneConfigured(), Readiness: current.cloneReadiness(),
		Observations: observations, Generations: current.cloneGenerations(),
		IdentityRevisions: current.cloneIdentityRevisions(), Rules: current.rules,
	}))
	r.InvalidateListCache()
	return true
}

func providerIdentityChanged(
	current *providerRegistrySnapshot,
	providerID string,
	entry CatalogEntry,
	credentialValue string,
	credentialStored bool,
	configured bool,
) bool {
	prev, ok := current.entries[providerID]
	if !ok {
		return true
	}
	return prev.BaseURL != entry.BaseURL ||
		prev.Kind != entry.Kind ||
		prev.EndpointStyle != entry.EndpointStyle ||
		prev.RequiresAPIKey != entry.RequiresAPIKey ||
		prev.AmbientAuth != entry.AmbientAuth ||
		current.credentialValues[providerID] != credentialValue ||
		current.credentialStored[providerID] != credentialStored ||
		current.configured[providerID] != configured
}

func sameProviderGeneration(expected, current *providerRegistrySnapshot, providerID string) bool {
	if expected == nil || current == nil {
		return false
	}
	if expected.generations[providerID] != current.generations[providerID] {
		return false
	}
	entry, exists := current.entries[providerID]
	if _, existed := expected.entries[providerID]; existed != exists {
		return false
	}
	return !exists || !providerIdentityChanged(expected, providerID, entry,
		current.credentialValues[providerID], current.credentialStored[providerID], current.configured[providerID])
}

// nextIdentityRevision returns a number no provider has held, so a provider
// that was removed and added again never matches its earlier self. The caller
// holds mutationMu.
func (r *registryCore) nextIdentityRevision() uint64 {
	r.lastIdentityRevision++
	return r.lastIdentityRevision
}

func (r *registryCore) providerRetryPolicy(entry CatalogEntry) providerretry.ProviderHTTPRetry {
	policy := entry.HTTPRetry.Clone()
	if r.catalog != nil {
		policy = policy.BindCapacitySchedule(r.catalog.CapacityPolicy().Retry)
	}
	policy = policy.BindCapacityCoordinator(registryCapacityCoordinator{gate: &r.capacityGate})
	policy = policy.BindRateGate(r.rateGate, entry.ID)
	endpoint, err := url.Parse(entry.BaseURL)
	if err != nil || endpoint.Hostname() == "" {
		return policy
	}
	port := endpoint.Port()
	if port == "" {
		port = "80"
		if strings.EqualFold(endpoint.Scheme, "https") {
			port = "443"
		}
	}
	policy = policy.BindRateGate(r.rateGate, strings.ToLower(endpoint.Scheme+"://"+endpoint.Hostname())+":"+port)
	return policy
}

func (r *registryCore) publishSnapshot(next *providerRegistrySnapshot) {
	r.snapshot.Store(next)
	// Shutdown may have observed the preceding generation during a rebuild.
	if r.closed.Load() {
		next.closeProviderConnections()
	}
}

func closeProviderIdleConnections(p modelcall.Provider) {
	if owner, ok := p.(interface{ CloseIdleConnections() }); ok {
		owner.CloseIdleConnections()
	}
}

func (s *providerRegistrySnapshot) closeProviderConnections() {
	if s == nil {
		return
	}
	for _, p := range s.providers {
		closeProviderIdleConnections(p)
	}
}
