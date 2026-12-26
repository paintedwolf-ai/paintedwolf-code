package llm

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/llm/discovery"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerauth"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/modelfeed"
	"github.com/lycaon/lycaon/internal/pricing"
	"github.com/lycaon/lycaon/pkg/api"
)

// RefreshDiscovery invalidates one discovered model list.
func (r *registryDiscovery) RefreshDiscovery(providerID string) {
	r.discovery.Invalidate(providerID)
	r.cloudflareUsage.InvalidateAll()
	r.InvalidateListCache()
}

// RefreshModels invalidates and reloads one discovered model list.
func (r *registryDiscovery) RefreshModels(ctx context.Context, providerID string) error {
	providerID = strings.TrimSpace(providerID)
	configured, err := r.ensureConfigured(ctx, providerID)
	if err != nil {
		return err
	}
	if !configured {
		return &failure.ProviderNotConfiguredError{ProviderID: providerID}
	}
	snapshot := r.snapshot.Load()
	if snapshot == nil {
		return fmt.Errorf("provider not found")
	}
	entry, ok := snapshot.entries[providerID]
	if !ok {
		return fmt.Errorf("provider not found")
	}
	r.RefreshDiscovery(providerID)
	profile := providerprofile.Default()
	if p := snapshot.providers[providerID]; p != nil {
		profile = p.Profile()
	}
	discovered, err := r.discoverModelsFresh(ctx, entry.ID, profile, entry.BaseURL, snapshot.credentialValues[providerID])
	if err != nil {
		return err
	}
	feedDoc, feedStatus, feedUsable := r.feedSnapshot()
	merged := mergeAssignableModels(
		entry.Kind, entry.Models, discovered, nil, feedDoc, feedStatus, feedUsable,
	)
	if profileRequiresAuthProbe(profile) {
		r.publishHydratedProviders(snapshot, map[string][]modelinfo.Entry{providerID: merged.Models})
		r.InvalidateListCache()
		return nil
	}
	r.publishCatalogRefreshResult(snapshot, providerID, merged.Models)
	return nil
}

func profileRequiresAuthProbe(profile providerprofile.Profile) bool {
	return profile.Discovery == providerprofile.DiscoveryAzure ||
		strings.TrimSpace(profile.DiscoveryProfile.AuthProbePath) != ""
}

// EffectiveModels returns catalog models merged with live discovery when configured.
func (r *registryRouting) EffectiveModels(ctx context.Context, providerID string) []modelinfo.Entry {
	return r.resolveModels(ctx, providerID).Models
}

func (r *registryRouting) resolveModels(ctx context.Context, providerID string) mergeResult {
	snapshot := r.snapshot.Load()
	if snapshot == nil {
		return mergeResult{DiscoveryStatus: DiscoveryStatusSkipped}
	}
	entry, ok := snapshot.entries[providerID]
	if !ok {
		return mergeResult{DiscoveryStatus: DiscoveryStatusSkipped}
	}
	result := r.mergeForEntrySnapshot(ctx, entry, snapshot)
	r.publishHydratedProviders(snapshot, map[string][]modelinfo.Entry{entry.ID: result.Models})
	return result
}

// modelMetadata reads usable prices and capabilities without network waits.
func (r *registryRouting) modelMetadata(providerID string) []modelinfo.Entry {
	result, refresh := r.modelSnapshot(context.Background(), providerID)
	refresh()
	return result.Models
}

// DiscoveredRate returns validated live prices for the selected model.
func (r *registryDiscovery) DiscoveredRate(providerID, model string) (pricing.Rate, bool) {
	return modelinfo.DiscoveredRateFromEntries(r.modelMetadata(providerID), model)
}

// LocalFree reads the catalog classification for per-token charges.
func (r *registryDiscovery) LocalFree(instanceID string) bool {
	if r == nil {
		return false
	}
	snapshot := r.snapshot.Load()
	if snapshot == nil {
		return false
	}
	entry, ok := snapshot.entries[instanceID]
	return ok && entry.LocalFree
}

// PricedAsModelID resolves the effective model’s pricing identity.
func (r *registryDiscovery) PricedAsModelID(instanceID, model string) string {
	if r == nil {
		return model
	}
	kind, _ := r.ProviderKind(instanceID)
	for _, m := range r.modelMetadata(instanceID) {
		if !modelinfo.EquivalentID(kind, m.ID, model) {
			continue
		}
		if pa := strings.TrimSpace(m.PricedAs); pa != "" {
			return pa
		}
		return model
	}
	return model
}

// ModelExists reports whether modelID is known for providerID, including live discovery.
func (r *registryDiscovery) ModelExists(providerID, modelID string) bool {
	if strings.TrimSpace(modelID) == "" {
		return true
	}
	kind, _ := r.ProviderKind(providerID)
	for _, m := range r.modelMetadata(providerID) {
		if modelinfo.EquivalentID(kind, m.ID, modelID) {
			return true
		}
	}
	return false
}

// TestConnectivity validates credentials through model discovery.
func (r *registryDiscovery) TestConnectivity(ctx context.Context, providerID string) (modelCount int, err error) {
	providerID = strings.TrimSpace(providerID)
	configured, err := r.ensureConfigured(ctx, providerID)
	if err != nil {
		return 0, err
	}
	if !configured {
		return 0, &failure.ProviderNotConfiguredError{ProviderID: providerID}
	}
	snapshot := r.snapshot.Load()
	if snapshot == nil {
		return 0, fmt.Errorf("provider not found")
	}
	entry, ok := snapshot.entries[providerID]
	if !ok {
		return 0, fmt.Errorf("provider not found")
	}
	r.RefreshDiscovery(providerID)
	profile := providerprofile.Default()
	if p := snapshot.providers[providerID]; p != nil {
		profile = p.Profile()
	}
	if profile.Discovery == providerprofile.DiscoveryAzure {
		if probeErr := discovery.ProbeAzureDataPlane(ctx, entry.BaseURL, snapshot.credentialValues[providerID], r.discoveryClient); probeErr != nil {
			return 0, r.finishConnectivityFailure(snapshot, providerID, probeErr)
		}
	}
	if strings.TrimSpace(profile.DiscoveryProfile.AuthProbePath) != "" {
		probeCtx, cancel := context.WithTimeout(ctx, discoverModelsTimeout)
		probeErr := discovery.ProbeCredential(
			probeCtx,
			entry.ID,
			entry.BaseURL,
			snapshot.credentialValues[providerID],
			r.discoveryClient,
			profile.DiscoveryProfile,
		)
		cancel()
		if probeErr != nil {
			return 0, r.finishConnectivityFailure(snapshot, providerID, probeErr)
		}
	}
	discovered, err := r.discoverModelsFresh(
		ctx,
		entry.ID,
		profile,
		entry.BaseURL,
		snapshot.credentialValues[providerID],
	)
	if err != nil {
		return 0, r.finishConnectivityFailure(snapshot, providerID, err)
	}
	feedDoc, feedStatus, feedUsable := r.feedSnapshot()
	merged := mergeAssignableModels(
		entry.Kind, entry.Models, discovered, nil, feedDoc, feedStatus, feedUsable,
	)
	if !r.publishConnectivityResult(snapshot, providerID, merged.Models) {
		return 0, &failure.ProviderConfigurationChangedError{ProviderID: providerID}
	}
	return len(merged.Models), nil
}

func (r *registryDiscovery) finishConnectivityFailure(
	snapshot *providerRegistrySnapshot,
	providerID string,
	err error,
) error {
	if !r.recordConnectivityFailure(snapshot, providerID, connectivityFailureObservation(err)) {
		return &failure.ProviderConfigurationChangedError{ProviderID: providerID}
	}
	return err
}

func connectivityFailureObservation(err error) api.ProviderConnectionTest {
	now := time.Now().UTC()
	if _, ok := failure.AsProviderCredentialRejected(err); ok {
		return api.ProviderConnectionTest{
			Status:    "credential_rejected",
			Code:      api.ApiErrorCodeProviderCredentialRejected,
			Message:   "The provider rejected the API key.",
			CheckedAt: now,
		}
	}
	if _, ok := failure.AsProviderRateLimited(err); ok {
		return api.ProviderConnectionTest{
			Status:    "rate_limited",
			Code:      api.ApiErrorCodeProviderRateLimited,
			Message:   "The provider rate-limited the connection check. Try again shortly.",
			CheckedAt: now,
		}
	}
	if _, ok := failure.AsProviderServer(err); ok {
		return api.ProviderConnectionTest{
			Status:    "server_error",
			Code:      api.ApiErrorCodeProviderServerError,
			Message:   "The provider returned a server error.",
			CheckedAt: now,
		}
	}
	if refused, ok := httpclient.AsRedirectRefused(err); ok {
		return api.ProviderConnectionTest{
			Status:    "failed",
			Code:      api.ApiErrorCodeEndpointRedirected,
			Message:   failure.RedirectedMessage(refused),
			CheckedAt: now,
		}
	}
	if httpclient.Unreachable(err) {
		return api.ProviderConnectionTest{
			Status:    "unreachable",
			Code:      api.ApiErrorCodeModelCatalogUnreachable,
			Message:   "Could not reach the provider.",
			CheckedAt: now,
		}
	}
	return api.ProviderConnectionTest{
		Status:    "failed",
		Code:      api.ApiErrorCodeModelCatalogRefreshFailed,
		Message:   "The provider rejected the request or returned an invalid response.",
		CheckedAt: now,
	}
}

func (r *registryCore) effectiveModelsForEntryLocked(
	ctx context.Context,
	entry CatalogEntry,
	p modelcall.Provider,
	apiKey string,
	configured bool,
	feedDoc *modelfeed.Document,
	feedStatus string,
	feedUsable bool,
) []modelinfo.Entry {
	if !configured {
		return nil
	}
	profile := p.Profile()
	discovered, discoverErr := r.discoverModelsCurrent(ctx, entry.ID, profile, entry.BaseURL, apiKey)
	merged := mergeAssignableModels(
		entry.Kind, entry.Models, discovered, discoverErr, feedDoc, feedStatus, feedUsable,
	)
	return merged.Models
}

func (r *registryCore) mergeForEntrySnapshot(
	ctx context.Context,
	entry CatalogEntry,
	snapshot *providerRegistrySnapshot,
) mergeResult {
	feedDoc, feedStatus, feedUsable := r.feedSnapshot()
	return r.mergeForEntrySnapshotWithFeed(
		ctx, entry, snapshot, feedDoc, feedStatus, feedUsable, r.discoverModelsFresh,
	)
}

func (r *registryCore) mergeForEntrySnapshotWithFeed(
	ctx context.Context,
	entry CatalogEntry,
	snapshot *providerRegistrySnapshot,
	feedDoc *modelfeed.Document,
	feedStatus string,
	feedUsable bool,
	discover discoverModels,
) mergeResult {
	if snapshot == nil || !snapshot.configured[entry.ID] {
		return mergeResult{
			CatalogAuthoritative: CatalogAuthoritative(entry.Kind, feedUsable),
			CatalogStatus:        feedStatus,
			DiscoveryStatus:      DiscoveryStatusSkipped,
			Models:               nil,
		}
	}
	profile := providerprofile.Default()
	if p := snapshot.providers[entry.ID]; p != nil {
		profile = p.Profile()
	}
	discovered, discoverErr := discover(
		ctx,
		entry.ID,
		profile,
		entry.BaseURL,
		snapshot.credentialValues[entry.ID],
	)
	merged := mergeAssignableModels(
		entry.Kind, entry.Models, discovered, discoverErr, feedDoc, feedStatus, feedUsable,
	)
	return merged
}

func (r *registryCore) feedSnapshot() (doc *modelfeed.Document, status string, usable bool) {
	feed := r.modelFeed.Load()
	if feed == nil {
		return nil, modelfeed.StatusUnavailable, false
	}
	return feed.Snapshot()
}

func (r *registryCore) entryReadiness(ctx context.Context, entry CatalogEntry, apiKey string) (providerReadiness, bool) {
	// An ambient chain's probe also covers a stored key for that kind.
	switch entry.AmbientAuth {
	case providerauth.ChainAWSSDK:
		probeCtx, cancel := context.WithTimeout(ctx, discovery.BedrockTimeout)
		defer cancel()
		configuration, authentication := providerauth.BedrockReadiness(probeCtx, entry.BaseURL, apiKey)
		return providerReadiness{Configuration: configuration, Authentication: authentication},
			providerauth.Ready(configuration, authentication)
	case providerauth.ChainGoogleADC:
		probeCtx, cancel := context.WithTimeout(ctx, discovery.VertexTimeout)
		defer cancel()
		configuration, authentication := providerauth.VertexReadiness(probeCtx)
		return providerReadiness{Configuration: configuration, Authentication: authentication},
			providerauth.Ready(configuration, authentication)
	}
	state := providerReadiness{Configuration: providerauth.ConfigurationValid, Authentication: providerauth.AuthenticationNotApplicable}
	if entry.RequiresAPIKey {
		state.Authentication = providerauth.AuthenticationMissing
		if strings.TrimSpace(apiKey) != "" {
			state.Authentication = providerauth.AuthenticationUnverified
		}
	}
	if entry.kind().RequiresAccountID {
		if _, err := openaicompat.CloudflareAccountIDFromBaseURL(entry.BaseURL); err != nil {
			state.Configuration = providerauth.ConfigurationInvalid
		}
	}
	return state, providerauth.Ready(state.Configuration, state.Authentication)
}

// ModelHasVision reports whether providerID/modelID declares the vision modality.
func (r *registryDiscovery) ModelHasVision(ctx context.Context, providerID, modelID string) bool {
	if r == nil {
		return false
	}
	providerID = strings.TrimSpace(providerID)
	modelID = strings.TrimSpace(modelID)
	if providerID == "" || modelID == "" {
		return false
	}
	kind, _ := r.ProviderKind(providerID)
	for _, m := range r.resolveSelectedModel(ctx, providerID, modelID).Models {
		if modelinfo.EquivalentID(kind, m.ID, modelID) {
			return modelinfo.Supported(m.EffectiveCapabilities().Vision)
		}
	}
	return false
}
