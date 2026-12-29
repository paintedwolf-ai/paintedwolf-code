package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/catalogruntime"
	"github.com/lycaon/lycaon/internal/configdir"
	providercredentials "github.com/lycaon/lycaon/internal/llm/credentials"
	"github.com/lycaon/lycaon/internal/llm/discovery"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerhttp"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/modelfeed"
)

// NewService loads catalog, credentials, policy, registry, and router.
func NewService(ctx context.Context, mock modelcall.LLMClient, local *nativegen.Availability, modelFeed *modelfeed.Feed, utilityPolicy UtilityCallsPolicy) (*Service, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	catalog, err := NewProviderCatalog()
	if err != nil {
		return nil, err
	}
	slot, err := providercredentials.DefaultSlot()
	if err != nil {
		return nil, err
	}
	credentials, err := providercredentials.Open(slot)
	if err != nil {
		return nil, err
	}
	policy, err := NewPolicyStore()
	if err != nil {
		return nil, err
	}
	registry, err := NewRegistry(ctx, catalog, credentials, local)
	if err != nil {
		return nil, err
	}
	registry.thinkingPolicy.Store(policy)
	feed := modelFeed
	if feed == nil {
		var feedErr error
		feed, feedErr = modelfeed.New(modelfeed.Options{})
		if feedErr != nil {
			return nil, errors.Join(fmt.Errorf("modelfeed: %w", feedErr), registry.Close(context.WithoutCancel(ctx)))
		}
	}
	registry.SetModelFeed(ctx, feed)
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, registry.Close(context.WithoutCancel(ctx)))
	}
	var refreshCancel context.CancelFunc
	var refreshDone <-chan struct{}
	if utilityPolicy.Enabled() {
		refreshCancel, refreshDone = startModelFeedRefresh(ctx, feed)
	}
	router := NewStaticModelRouter(policy).WithLocalDefault(registry.IncludedModel)
	utility := NewUtilityPlane()
	registry.SetUtilityPlane(utility)
	capacity := NewCapacityGate(catalog.CapacityPolicy())
	registry.SetCapacityGate(capacity)

	svc := &Service{
		modelFeedRefreshCancel: refreshCancel,
		modelFeedRefreshDone:   refreshDone,
		Catalog:                catalog,
		Credentials:            credentials,
		Registry:               registry,
		Policy:                 policy,
		Router:                 router,
		Mock:                   WrapLLMClientIfDebug(mock, "mock"),
		Utility:                utility,
		Capacity:               capacity,
		Refusals:               providerretry.NewModelRefusalGate(),
		utilityCallsPolicy:     utilityPolicy,
	}
	if local != nil && local.Store != nil {
		if err := local.Store.BindSelectedRoles(svc.initializeLocalRoles); err != nil {
			if local.Runtime != nil {
				local.Runtime.ReportSelectionError(err)
			} else {
				registry.localStartup.Detail = err.Error()
			}
		}
	}
	if local != nil && local.OfflineInstaller && local.Runtime != nil {
		local.Runtime.SetupInstaller(local.OfflineTier, svc.initializeLocalRoles, func() { registry.RefreshDiscovery(IncludedProviderID); svc.ResetPlanes() }) //nolint:contextcheck // The runtime owns the installer transfer.
	}
	return svc, nil
}

func startModelFeedRefresh(parent context.Context, feed *modelfeed.Feed) (context.CancelFunc, <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = feed.Refresh(ctx)
	}()
	return cancel, done
}

// Close stops the model catalog refresh.
func (s *Service) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	var cacheRefreshErr error
	if s.CacheRefresh != nil {
		s.CacheRefresh.Stop()
		if s.cacheRefreshDone != nil {
			select {
			case <-s.cacheRefreshDone:
			case <-ctx.Done():
				cacheRefreshErr = ctx.Err()
			}
		}
	}
	if s.modelFeedRefreshCancel != nil {
		s.modelFeedRefreshCancel()
	}
	if err := s.Registry.Close(ctx); err != nil {
		return err
	}
	if s.modelFeedRefreshDone != nil {
		select {
		case <-s.modelFeedRefreshDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return cacheRefreshErr
}

// NewRegistry builds providers from catalog and stored credentials.
func NewRegistry(ctx context.Context, catalog *ProviderCatalog, credentials *providercredentials.Store, local *nativegen.Availability) (*Registry, error) {
	return newRegistryWithDiscoveryClient(ctx, catalog, credentials, local, providerhttp.DiscoveryClient(discoverModelsTimeout))
}

func newRegistryWithDiscoveryClient(ctx context.Context, catalog *ProviderCatalog, credentials *providercredentials.Store, local *nativegen.Availability, client *http.Client) (*Registry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	roleExclusions, err := LoadRoleExclusions()
	if err != nil {
		return nil, err
	}
	rateDirectory := os.Getenv("LYCAON_LLM_RATE_STATE_DIR")
	if rateDirectory != "" && (!configdir.IsHarnessChannel() || !filepath.IsAbs(rateDirectory)) {
		return nil, fmt.Errorf("shared provider rate state requires an absolute directory in the isolated harness")
	}
	r := &Registry{}
	if local != nil {
		r.localRuntime = local.Runtime
		r.localStartup = local.Initial
		r.localStore = local.Store
		r.offlineInstaller = local.OfflineInstaller
	}
	r.rateGate = providerretry.NewProviderRateGate(rateDirectory)
	r.catalog = catalog
	r.credentials = credentials
	r.discovery = discovery.NewCache(nil, lastingDiscovery)
	r.cloudflareUsage = openaicompat.NewCloudflareUsageCache()
	r.discoveryClient = client
	r.roleExclusions = roleExclusions
	r.listCache = catalogruntime.NewSnapshotCache(providerListCacheTTL, cloneProviderMetaList)
	// Initial discovery belongs to the allocating startup.
	if err := r.rebuild(ctx); err != nil {
		return nil, errors.Join(err, r.Close(context.WithoutCancel(ctx)))
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, r.Close(context.WithoutCancel(ctx)))
	}
	return r, nil
}

// Close stops in-flight discovery and releases pooled discovery connections.
func (r *Registry) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	var err error
	if r.discovery != nil {
		err = r.discovery.Close(ctx)
	}
	r.closed.Store(true)
	r.modelFeed.Store(nil)
	r.snapshot.Load().closeProviderConnections()
	if r.discoveryClient != nil {
		providerhttp.Retire(r.discoveryClient)
	}
	return err
}

// SetModelFeed sets the shared model feed.
func (r *registryDiscovery) SetModelFeed(ctx context.Context, feed *modelfeed.Feed) {
	r.modelFeed.Store(feed)
	r.InvalidateListCache()
	if feed == nil {
		return
	}
	feed.AddRefreshListener(func() {
		if r.modelFeed.Load() != feed {
			return
		}
		_ = r.rebuild(context.WithoutCancel(ctx))
	})
	// Publish an existing disk snapshot immediately.
	_ = r.rebuild(ctx)
}
