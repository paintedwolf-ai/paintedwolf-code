package llm

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/modelfeed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

const parkedIdentityModel = "claude-sonnet-4-6"

type parkedIdentityFixture struct {
	service   *Service
	feed      *modelfeed.Feed
	clock     *promptcachesim.FakeClock
	tracker   *barrierLedgerTracker
	refreshes func() int
}

// newParkedIdentityFixture parks one session behind a catalog provider with a
// stored key, with a model feed that publishes from fixture bytes.
func newParkedIdentityFixture(t *testing.T) *parkedIdentityFixture {
	t.Helper()
	clock := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))
	policy := testAnthropicDualTTLPolicy()
	profile := promptcachesim.ResolveProfile(policy, promptcachesim.GrammarAnthropicMessages, parkedIdentityModel)
	counter := promptcachesim.NewFixtureCounter("identity", func(s string) int { return max(1, len(s)/4) })
	server, mu, bodies := newHostComposedAnthropicSimServer(promptcachesim.NewSimulator(clock), profile, counter)
	t.Cleanup(server.Close)

	// Each kind keeps its shipped cache policy; without one nothing is parked.
	// The model runs without thinking, which a cache refresh cannot carry.
	catalog := mustTestProviderCatalog(t, CatalogEntry{
		ID: "parked", Kind: "anthropic", BaseURL: server.URL, Models: []modelinfo.Entry{{ID: parkedIdentityModel, ReasoningEffort: "none"}},
	})
	credentials := credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age"))
	testutil.FailErr(t, "store key", credentials.Set("parked", "fixture-key"))
	registry, err := fixtureRegistry(t, catalog, credentials, nil)
	testutil.FailErr(t, "open registry", err)
	registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	feed, err := modelfeed.New(modelfeed.Options{
		CacheDir: t.TempDir(),
		GetBytes: func(context.Context, string) ([]byte, error) { return []byte(`{}`), nil },
	})
	testutil.FailErr(t, "open model feed", err)
	registry.SetModelFeed(t.Context(), feed)

	fixture := &parkedIdentityFixture{
		service: &Service{
			Catalog: catalog, Credentials: credentials, Registry: registry,
			Capacity: NewCapacityGate(CapacityPolicy{}), Refusals: providerretry.NewModelRefusalGate(),
		},
		feed: feed, clock: clock, tracker: &barrierLedgerTracker{},
		refreshes: func() (count int) {
			mu.Lock()
			defer mu.Unlock()
			for _, body := range *bodies {
				var request struct {
					MaxTokens *int `json:"max_tokens"`
				}
				if json.Unmarshal(body, &request) == nil && request.MaxTokens != nil && *request.MaxTokens == 0 {
					count++
				}
			}
			return count
		},
	}
	fixture.service.AttachCacheRefresh(t.Context(), CacheRefreshWiringConfig{
		Clock: clock, TickCh: make(chan time.Time), Ledger: fixture.tracker, Tracker: fixture.tracker,
		SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		RatesFor:        func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
	})
	t.Cleanup(fixture.service.CacheRefresh.Stop)

	provider, err := registry.Get("parked")
	testutil.FailErr(t, "resolve provider", err)
	_, err = provider.Complete(t.Context(), makeDualTTLRefreshRequest("session", "coordinator", parkedIdentityModel,
		strings.Repeat("standing policy section. ", 600), strings.Repeat("history turn context. ", 600)))
	testutil.FailErr(t, "foreground turn", err)
	if !fixture.service.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "session", AgentID: "coordinator", LeaseID: "lease",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("the foreground turn left nothing to park")
	}
	clock.Advance(4*time.Minute + 35*time.Second)
	return fixture
}

func (f *parkedIdentityFixture) refreshFeed(t *testing.T) {
	t.Helper()
	before := f.service.Registry.snapshot.Load()
	_, err := f.feed.Refresh(t.Context())
	testutil.FailErr(t, "refresh model feed", err)
	if f.service.Registry.snapshot.Load() == before {
		t.Fatal("the feed refresh did not rebuild the registry")
	}
}

func TestParkedCacheOutlivesARebuildThatKeepsTheProvider(t *testing.T) {
	t.Run("before the cache refresh", func(t *testing.T) {
		f := newParkedIdentityFixture(t)
		f.refreshFeed(t)
		if out := f.service.CacheRefresh.Step(t.Context(), "session", "coordinator"); !out.Succeeded {
			t.Fatalf("cache refresh after a model feed refresh = %+v, want it sent", out)
		}
	})
	t.Run("between screening and sending", func(t *testing.T) {
		f := newParkedIdentityFixture(t)
		f.tracker.onBegin = func() { f.refreshFeed(t) }
		if out := f.service.CacheRefresh.Step(t.Context(), "session", "coordinator"); !out.Succeeded {
			t.Fatalf("cache refresh during a model feed refresh = %+v, want it sent", out)
		}
	})
}

func TestParkedCacheEndsWhenTheProviderIdentityChanges(t *testing.T) {
	putEntry := func(edit func(*ProviderEntry)) func(*testing.T, *Service) {
		return func(t *testing.T, s *Service) {
			t.Helper()
			current, ok := s.Catalog.Get("parked")
			if !ok {
				t.Fatal("parked provider missing")
			}
			entry := providerEntryOf(current)
			edit(&entry)
			testutil.FailErr(t, "put provider", s.Catalog.Put(entry))
		}
	}
	setKey := func(t *testing.T, s *Service) {
		t.Helper()
		testutil.FailErr(t, "change key", s.Credentials.Set("parked", "another-fixture-key"))
	}
	for name, change := range map[string]func(*testing.T, *Service){
		"key":     setKey,
		"address": putEntry(func(e *ProviderEntry) { e.BaseURL += "/other" }),
		"trust":   putEntry(func(e *ProviderEntry) { e.SecretScreenTrust = "destination" }),
		"key while the provider was removed": func(t *testing.T, s *Service) {
			t.Helper()
			entry, _ := s.Catalog.Get("parked")
			_, err := s.Catalog.Remove("parked")
			testutil.FailErr(t, "remove provider", err)
			testutil.FailErr(t, "rebuild without provider", s.Registry.Reload(t.Context()))
			setKey(t, s)
			testutil.FailErr(t, "add provider", s.Catalog.Put(providerEntryOf(entry)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newParkedIdentityFixture(t)
			change(t, f.service)
			testutil.FailErr(t, "rebuild", f.service.Registry.Reload(t.Context()))
			out := f.service.CacheRefresh.Step(t.Context(), "session", "coordinator")
			if !out.EndedForPark || out.Reason != "scope_changed" || f.refreshes() != 0 {
				t.Fatalf("cache refresh after the change = %+v with %d cache refreshes sent, want the park ended and none sent", out, f.refreshes())
			}
		})
	}
}
