package llm

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/catalogruntime"
	"github.com/lycaon/lycaon/internal/destconfig"
	providercredentials "github.com/lycaon/lycaon/internal/llm/credentials"
	"github.com/lycaon/lycaon/internal/llm/discovery"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/modelfeed"
	"github.com/lycaon/lycaon/internal/modelstore"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/pkg/api"
)

// Registry implements ProviderRegistry with catalog + credentials.
type Registry struct {
	registryCatalog
}

type registryCatalog struct {
	registryDiscovery
}

type registryDiscovery struct {
	registryRouting
}

type registryRouting struct {
	registryCore
}

type registryCore struct {
	registryState
	offlineInstaller bool
	localStore       *modelstore.Store
	localRuntime     *nativegen.Runtime
	localStartup     nativegen.Readiness
	discovery        *discovery.Cache
	cloudflareUsage  *openaicompat.CloudflareUsageCache
	discoveryClient  *http.Client
	roleExclusions   RoleExclusions
	// modelFeed has independent synchronization.
	modelFeed atomic.Pointer[modelfeed.Feed]
	listCache *catalogruntime.SnapshotCache[[]api.ProviderMeta]
	// outboundSecretScreen is the final provider boundary.
	outboundSecretScreen  OutboundSecretScreen
	outboundScreenRev     atomic.Uint64
	foregroundDecoratorFn func(modelcall.Provider) modelcall.Provider
}

type registryState struct {
	closed         atomic.Bool
	thinkingPolicy atomic.Pointer[PolicyStore]
	utilityPlane   atomic.Pointer[UtilityPlane]
	capacityGate   atomic.Pointer[CapacityGate]
	rateGate       *providerretry.ProviderRateGate
	mutationMu     sync.Mutex
	// lastIdentityRevision is guarded by mutationMu.
	lastIdentityRevision uint64
	screenMu             sync.RWMutex
	catalog              *ProviderCatalog
	credentials          *providercredentials.Store
	snapshot             atomic.Pointer[providerRegistrySnapshot]
}

const providerListCacheTTL = 30 * time.Second

// Usage-probe budget during provider listing.
const cloudflareUsageFetchTimeout = 2 * time.Second

// RoleExclusions returns the registry's model restrictions.
func (r *Registry) RoleExclusions() RoleExclusions {
	if r == nil {
		return RoleExclusions{}
	}
	return cloneRoleExclusions(r.roleExclusions)
}

// SetUtilityPlane attaches the shared utility plane so decorated providers
// admit unadmitted calls on limited providers as foreground work.
func (r *Registry) SetUtilityPlane(plane *UtilityPlane) {
	if r == nil {
		return
	}
	r.utilityPlane.Store(plane)
}

// SetCapacityGate attaches the shared capacity gate so provider retry policies
// coordinate wakeups by capacity scope.
func (r *Registry) SetCapacityGate(gate *CapacityGate) {
	if r == nil {
		return
	}
	r.capacityGate.Store(gate)
}

type registryCapacityCoordinator struct {
	gate *atomic.Pointer[CapacityGate]
}

func (c registryCapacityCoordinator) ReserveWakeupWithin(providerID, model string, desired time.Time, deadline time.Time, hasDeadline bool) (time.Time, bool) {
	if c.gate == nil {
		if hasDeadline && !desired.Before(deadline) {
			return desired, false
		}
		return desired, true
	}
	return c.gate.Load().ReserveWakeupWithin(providerID, model, desired, deadline, hasDeadline)
}

func (c registryCapacityCoordinator) ReleaseWakeup(providerID, model string, wakeAt time.Time) {
	if c.gate == nil {
		return
	}
	c.gate.Load().ReleaseWakeup(providerID, model, wakeAt)
}

// SetOutboundSecretScreen sets the final plaintext screen.
func (r *Registry) SetOutboundSecretScreen(screen OutboundSecretScreen) {
	if r == nil {
		return
	}
	r.screenMu.Lock()
	r.outboundSecretScreen = screen
	r.outboundScreenRev.Add(1)
	r.screenMu.Unlock()
}

// OutboundScreenRevision returns the monotonic revision of the installed
// outbound secret screen so cached refresh scopes invalidate on screen changes.
func (r *Registry) OutboundScreenRevision() uint64 {
	if r == nil {
		return 0
	}
	return r.outboundScreenRev.Load()
}

// ScreenOutbound applies the final plaintext screen a provider request passes.
func (r *Registry) ScreenOutbound(ctx context.Context, destination ScreenDestination, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
	return r.outboundScreen().Screen(ctx, destination, req)
}

func (r *Registry) outboundScreen() OutboundSecretScreen {
	r.screenMu.RLock()
	defer r.screenMu.RUnlock()
	if r.outboundSecretScreen == nil {
		return unwiredSecretScreen{}
	}
	return r.outboundSecretScreen
}

// ProviderKind returns the kind for a catalog instance.
func (r *registryCore) ProviderKind(instanceID string) (string, bool) {
	if r == nil {
		return "", false
	}
	if r.catalog != nil {
		if entry, ok := r.catalog.Get(instanceID); ok {
			kind := strings.TrimSpace(entry.Kind)
			if kind != "" {
				return kind, true
			}
		}
	}
	snapshot := r.snapshot.Load()
	if snapshot == nil {
		return "", false
	}
	entry, ok := snapshot.entries[instanceID]
	if !ok {
		return "", false
	}
	kind := strings.TrimSpace(entry.Kind)
	if kind == "" {
		return "", false
	}
	return kind, true
}

// ModelFeed returns the shared model feed.
func (r *Registry) ModelFeed() *modelfeed.Feed {
	if r == nil {
		return nil
	}
	return r.modelFeed.Load()
}

// resolveAPIKey returns the Settings-stored API key for the provider.
// Catalog environment hints do not configure providers.
func (r *registryCore) resolveAPIKey(entry CatalogEntry) string {
	if r.credentials == nil {
		return ""
	}
	if v, ok := r.credentials.Get(entry.ID); ok {
		return strings.TrimSpace(v.Value())
	}
	return ""
}

// ConfiguredHosts returns hostnames for configured provider endpoints.
func (r *Registry) ConfiguredHosts() []string {
	if r == nil {
		return nil
	}
	snapshot := r.snapshot.Load()
	if snapshot == nil {
		return nil
	}
	var out []string
	for _, id := range snapshot.ids {
		entry, exists := snapshot.entries[id]
		if !exists || !snapshot.configured[id] {
			continue
		}
		if entry.EndpointStyle.Normalize() != EndpointStyleURL {
			continue
		}
		if h := destconfig.Normalize(entry.BaseURL); h != "" {
			out = append(out, h)
		}
	}
	return out
}

// AnyConfigured reports whether any provider is configured.
func (r *Registry) AnyConfigured() bool {
	return r.ConfiguredCount() > 0
}

// ConfiguredCount returns the number of callable providers.
func (r *Registry) ConfiguredCount() int {
	if r == nil {
		return 0
	}
	snapshot := r.snapshot.Load()
	if snapshot == nil {
		return 0
	}
	count := 0
	for _, configured := range snapshot.configured {
		if configured {
			count++
		}
	}
	return count
}

// IsConfigured reports whether a provider can make API calls.
func (r *registryCore) IsConfigured(id string) bool {
	if r == nil {
		return false
	}
	snapshot := r.snapshot.Load()
	if snapshot == nil {
		return false
	}
	return snapshot.configured[strings.TrimSpace(id)]
}

// Get returns a typed configuration error for an unavailable provider.
func (r *Registry) Get(id string) (modelcall.Provider, error) {
	snapshot := r.snapshot.Load()
	if snapshot == nil {
		return nil, &failure.ProviderNotConfiguredError{ProviderID: id}
	}
	p, ok := snapshot.providers[id]
	if !ok {
		return nil, &failure.ProviderNotConfiguredError{ProviderID: id}
	}
	return r.decorateProvider(snapshot, p), nil
}

// Default returns the default configured provider.
func (r *Registry) Default() modelcall.Provider {
	snapshot := r.snapshot.Load()
	if snapshot == nil {
		return nil
	}
	if p, ok := snapshot.providers[snapshot.defaultID]; ok {
		return r.decorateProvider(snapshot, p)
	}
	for _, id := range snapshot.ids {
		return r.decorateProvider(snapshot, snapshot.providers[id])
	}
	return nil
}

// decorateProvider screens requests before starting the budget that encloses response retries.
func (r *Registry) decorateProvider(snapshot *providerRegistrySnapshot, p modelcall.Provider) modelcall.Provider {
	if p == nil {
		return nil
	}
	groupKey := modelcall.CapacityKey(p)
	capacity := modelcall.ProviderCapacity(p)
	var entry CatalogEntry
	var hasEntry bool
	if snapshot != nil {
		entry, hasEntry = snapshot.entries[p.ID()]
	}
	// Reasoning leaves the content channel before anything judges the payload.
	p = &reasoningMarkerProvider{Provider: p}
	if hasEntry {
		if len(entry.RejectionReasons) > 0 {
			p = &rejectionReasonProvider{inner: p, rules: entry.RejectionReasons}
		}
		p = &responseRetryProvider{inner: p, policy: entry.HTTPRetry.Clone()}
	}
	p = &dispatchProvider{Provider: &budgetedProvider{inner: p}}
	providerID := p.ID()
	screen := r.outboundScreen()
	destination := ScreenDestination{ID: providerID}
	if hasEntry {
		destination = ScreenDestination{
			ID:         entry.SecretDestinationID(),
			Label:      strings.TrimSpace(entry.Label),
			ProviderID: strings.TrimSpace(entry.ID),
			Trusted:    entry.SecretScreenTrusted(),
		}
	}
	resolveDestination := func() ScreenDestination {
		if snap := r.snapshot.Load(); snap != nil {
			if current, ok := snap.entries[providerID]; ok {
				return ScreenDestination{
					ID:         current.SecretDestinationID(),
					Label:      strings.TrimSpace(current.Label),
					ProviderID: strings.TrimSpace(current.ID),
					Trusted:    current.SecretScreenTrusted(),
				}
			}
		}
		return destination
	}
	limit := 0
	if snapshot != nil {
		limit = snapshot.capacityLimits[groupKey]
	}
	p = &secretScreenedProvider{
		inner:              p,
		destination:        destination,
		resolveDestination: resolveDestination,
		screen:             screen,
		registry:           r,
		capacityKey:        groupKey,
		limit:              limit,
		capacity:           capacity,
	}
	var snapRules *providerprofile.CatalogRules
	if snapshot != nil {
		snapRules = snapshot.rules
	}
	if dec := r.foregroundDecorator(); dec != nil {
		p = dec(p)
	}
	p = &lifecycleProvider{limit: limit, Provider: &thinkingPolicyProvider{Provider: p, registry: r, rules: snapRules}, capacity: capacity}
	return p
}

// SetForegroundDecorator registers an optional provider wrapper applied to
// decorated foreground providers returned by Registry.
func (r *Registry) SetForegroundDecorator(fn func(modelcall.Provider) modelcall.Provider) {
	if r == nil {
		return
	}
	r.screenMu.Lock()
	r.foregroundDecoratorFn = fn
	r.screenMu.Unlock()
}

func (r *Registry) foregroundDecorator() func(modelcall.Provider) modelcall.Provider {
	if r == nil {
		return nil
	}
	r.screenMu.RLock()
	defer r.screenMu.RUnlock()
	return r.foregroundDecoratorFn
}

// ProviderIdentityRevision returns a number that changes only when the address
// or credential of provider id does. An ordinary rebuild keeps it.
func (r *Registry) ProviderIdentityRevision(id string) (uint64, bool) {
	if r == nil {
		return 0, false
	}
	snap := r.snapshot.Load()
	if snap == nil {
		return 0, false
	}
	revision, ok := snap.identityRevisions[id]
	return revision, ok
}

// rawProviderWithIdentity atomically reads the underlying undecorated provider
// and its identity revision from one registry snapshot.
func (r *Registry) rawProviderWithIdentity(id string) (modelcall.Provider, uint64, error) {
	if r == nil {
		return nil, 0, context.Canceled
	}
	snap := r.snapshot.Load()
	if snap == nil {
		return nil, 0, context.Canceled
	}
	p, ok := snap.providers[id]
	if !ok || p == nil {
		return nil, 0, context.Canceled
	}
	if lp, ok := p.(*loggingProvider); ok {
		p = lp.inner
	}
	return p, snap.identityRevisions[id], nil
}

// Catalog exposes the underlying catalog.
func (r *Registry) Catalog() *ProviderCatalog {
	return r.catalog
}

// RenderRequest applies serving policy and serializes without contacting the provider.
func (r *Registry) RenderRequest(ctx context.Context, providerID, model string, req modelcall.CompletionRequest) (string, []byte, error) {
	if r == nil || r.catalog == nil {
		return "", nil, fmt.Errorf("render request: no provider catalog")
	}
	state := r.catalog.currentState()
	if state == nil || state.entries == nil {
		return "", nil, fmt.Errorf("render request: provider %q is not configured", providerID)
	}
	item, ok := state.entries.Get(providerID)
	if !ok {
		return "", nil, fmt.Errorf("render request: provider %q is not configured", providerID)
	}
	entry := cloneCatalogEntry(item.Spec)
	driver, err := newDriverForEntry(ctx, providerBuild{localRuntime: r.localRuntime, cloudflareUsage: r.cloudflareUsage, discoveryClient: r.discoveryClient, entry: entry})
	if err != nil {
		return entry.Kind, nil, fmt.Errorf("render request for %s: %w", entry.ID, err)
	}
	renderer, ok := driver.(modelcall.RequestRenderer)
	if !ok {
		return entry.Kind, nil, fmt.Errorf("render request: provider kind %q has no offline request serializer", entry.Kind)
	}
	req = dispatchedRequest(req, model)
	req.ControlCapture = nil
	req.CatalogRules = state.rules
	var declared modelinfo.Entry
	for _, candidate := range entry.Models {
		if candidate.ID == model {
			declared = candidate
			break
		}
	}
	req, err = (&thinkingPolicyProvider{Provider: driver, registry: r}).prepare(ctx, req, &declared)
	if err != nil {
		return entry.Kind, nil, err
	}
	body, err := renderer.RenderRequest(ctx, req)
	return entry.Kind, body, err
}

// dispatchedRequest is the request a registry dispatch hands its provider.
func dispatchedRequest(req modelcall.CompletionRequest, model string) modelcall.CompletionRequest {
	req.Model = model
	req.Messages = transcript.Project(req.Messages)
	return req
}

// StreamWithSelection streams from the configured provider.
func (r *Registry) StreamWithSelection(ctx context.Context, sel *ModelSelection, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return r.streamWithSelectionAdmitted(ctx, sel, req, nil)
}

func (r *Registry) streamWithSelectionAdmitted(ctx context.Context, sel *ModelSelection, req modelcall.CompletionRequest, adm *callAdmission) (<-chan modelcall.StreamChunk, error) {
	if sel == nil {
		return nil, fmt.Errorf("nil model selection")
	}
	providerID := strings.TrimSpace(sel.ProviderID)
	configured, err := r.ensureConfigured(ctx, providerID)
	if err != nil {
		return nil, err
	}
	if !configured {
		return nil, &failure.ProviderNotConfiguredError{ProviderID: providerID}
	}
	p, err := r.Get(providerID)
	if err != nil {
		return nil, err
	}
	return streamWithAdmission(ctx, p, dispatchedRequest(req, sel.Model), adm)
}

var _ modelcall.ProviderRegistry = (*Registry)(nil)

type unwiredSecretScreen struct{}

func (unwiredSecretScreen) Screen(context.Context, ScreenDestination, modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
	return modelcall.CompletionRequest{}, &ModelRequestSecretScreenFaultError{Stage: secretmatch.FaultStageScreenUnwired}
}
