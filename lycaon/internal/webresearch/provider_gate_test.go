package webresearch

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/credentialstore"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/webindex"
)

type memQuotaStore struct {
	mu    sync.Mutex
	count map[string]int
}

func (m *memQuotaStore) ProviderQuotaCount(_ context.Context, providerID, utcDay string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.count == nil {
		return 0, nil
	}
	return m.count[providerID+":"+utcDay], nil
}

func (m *memQuotaStore) ReserveProviderQuota(_ context.Context, providerID, utcDay string, cap int) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.count == nil {
		m.count = make(map[string]int)
	}
	key := providerID + ":" + utcDay
	if m.count[key] >= cap {
		return false, nil
	}
	m.count[key]++
	return true, nil
}

func TestProviderGateDailyCapPersisted(t *testing.T) {
	path := t.TempDir() + "/web-index.db"
	store, err := webindex.Open(t.Context(), path)
	testutil.FailErr(t, "Open index", err)
	defer func() { _ = store.Close() }()

	day := "2026-07-04"
	now := time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)
	g := newProviderGate("mwmbl", &PacingSpec{DailyCap: 2}, store, func() time.Time { return now })
	ctx := context.Background()
	if err := g.acquire(ctx, false); err != nil {
		testutil.FailErr(t, "acquire 1", err)
	}
	if err := g.acquire(ctx, false); err != nil {
		testutil.FailErr(t, "acquire 2", err)
	}
	if err := g.acquire(ctx, false); err == nil {
		t.Fatal("expected daily cap skip")
	}

	store2, err := webindex.Open(t.Context(), path)
	testutil.FailErr(t, "reopen index", err)
	defer func() { _ = store2.Close() }()
	count, err := store2.ProviderQuotaCount(ctx, "mwmbl", day)
	testutil.FailErr(t, "ProviderQuotaCount", err)
	if count != 2 {
		t.Fatalf("count = %d want 2", count)
	}
}

func TestProviderGate429Cooldown(t *testing.T) {
	now := time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)
	clock := now
	g := newProviderGate("mwmbl", &PacingSpec{Cooldown429S: 60}, &memQuotaStore{}, func() time.Time { return clock })
	g.coolDown()
	if err := g.acquire(context.Background(), false); err == nil {
		t.Fatal("expected cooldown skip")
	}
	clock = clock.Add(61 * time.Second)
	if err := g.acquire(context.Background(), false); err != nil {
		testutil.FailErr(t, "acquire after cooldown", err)
	}
}

func TestProviderGateResetCooldownPreservesDurableQuota(t *testing.T) {
	now := time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)
	quota := &memQuotaStore{}
	g := newProviderGate("mwmbl", &PacingSpec{DailyCap: 2, Cooldown429S: 60}, quota, func() time.Time { return now })
	testutil.FailErr(t, "first acquire", g.acquire(context.Background(), false))
	g.coolDown()
	g.resetCooldown()
	testutil.FailErr(t, "acquire after repair", g.acquire(context.Background(), false))
	if err := g.acquire(context.Background(), false); !errors.Is(err, ErrProviderPaced) {
		t.Fatalf("third acquire = %v want durable daily quota to remain spent", err)
	}
}

type stubGateProvider struct {
	id    string
	kind  ProviderKind
	calls int
}

func (p *stubGateProvider) ID() string               { return p.id }
func (p *stubGateProvider) Kind() ProviderKind       { return p.kind }
func (p *stubGateProvider) Configured(Settings) bool { return true }
func (p *stubGateProvider) Search(_ context.Context, _ Settings, _ string, _ int) providerOutcome {
	p.calls++
	return providerOutcome{providerID: p.id, ok: true, reason: ReasonOK}
}

func TestProviderGateCancelWhileWaitingReportsReasonCutAndPreservesHealth(t *testing.T) {
	now := time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)
	gate := newProviderGate("mwmbl", &PacingSpec{MinIntervalMS: 500}, &memQuotaStore{}, func() time.Time { return now })
	// Reserve the immediate slot so subsequent callers must wait.
	testutil.FailErr(t, "initial acquire", gate.acquire(context.Background(), false))

	inner := &stubGateProvider{id: "mwmbl", kind: KindKeyless}
	health := newProviderHealth("mwmbl", func() time.Time { return now })
	wrapped := &healthWrappedProvider{
		inner:  &gatedSearchProvider{inner: inner, gate: gate, entry: CatalogEntry{ID: "mwmbl"}},
		health: health,
	}

	for attempt := 0; attempt < providerHealthFailureThreshold+1; attempt++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		out := wrapped.Search(ctx, Settings{}, "test query", 5)
		if out.reason != ReasonCut {
			t.Fatalf("attempt %d: reason = %q, want %q", attempt, out.reason, ReasonCut)
		}
	}
	if inner.calls != 0 {
		t.Fatalf("inner calls = %d, want 0", inner.calls)
	}
	if health.isOpen() {
		t.Fatal("canceled gate waits tripped provider health cooldown")
	}
}

// A cooldown that starts while a search waits for its turn ends the wait.
func TestProviderGateCooldownEndsTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newProviderGate("p", &PacingSpec{MinIntervalMS: 6000, Cooldown429S: 60}, &memQuotaStore{}, nil)
		testutil.FailErr(t, "first turn", gate.acquire(t.Context(), false))
		inner := &stubGateProvider{id: "p", kind: KindKeyless}
		gated := &gatedSearchProvider{inner: inner, gate: gate, entry: CatalogEntry{ID: "p"}}
		done := make(chan providerOutcome, 1)
		go func() { done <- gated.Search(t.Context(), Settings{}, "test", 5) }()
		synctest.Wait()
		gate.coolDown()
		if out := <-done; out.reason != ReasonPaced || inner.calls != 0 {
			t.Errorf("outcome = %+v after %d calls, want paced without a call", out, inner.calls)
		}
	})
}

func TestProviderGateAuthenticatedBypass(t *testing.T) {
	now := time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)
	g := newProviderGate("github", &PacingSpec{MinIntervalMS: 60_000}, &memQuotaStore{}, func() time.Time { return now })
	entry := CatalogEntry{ID: "github", OptionalCredentialSlot: "github"}
	s := Settings{Keys: map[string]string{"github": "token"}}
	if err := g.acquire(context.Background(), providerAuthenticated(entry, s)); err != nil {
		testutil.FailErr(t, "authenticated acquire", err)
	}
	if err := g.acquire(context.Background(), providerAuthenticated(entry, s)); err != nil {
		testutil.FailErr(t, "authenticated acquire again", err)
	}
}

func TestMwmblConfiguredWithoutSettings(t *testing.T) {
	reg := testRegistry(t, nil)
	p := reg.Get("mwmbl")
	if p == nil {
		t.Fatal("missing mwmbl provider")
	}
	if !p.Configured(Settings{}) {
		t.Fatal("keyless mwmbl should be configured with zero settings")
	}
}

func TestCredentialSourceDistinguishesStoredAndEnvironment(t *testing.T) {
	stageCatalogYAML(t, `
providers:
  - id: github
    kind: keyless
    label: GitHub
    hint: GitHub
    test_query: test
    default_endpoint: https://api.github.com
    optional_credential_slot: github
    api_key_env: GITHUB_SEARCH_API_KEY
`)
	cat, err := LoadCatalog()
	testutil.FailErr(t, "load catalog", err)
	creds, openErr := OpenCredentialStore(credentialstore.Slot{Path: filepath.Join(t.TempDir(), "credential-vault.age"), Namespace: credentialstore.NamespaceWebResearch, Context: "web research"}, cat)
	testutil.FailErr(t, "open web research store", openErr)
	if got := creds.CredentialSource("github"); got != "none" {
		t.Fatalf("initial source = %q", got)
	}
	t.Setenv("GITHUB_SEARCH_API_KEY", "environment-key")
	if got := creds.CredentialSource("github"); got != "environment" {
		t.Fatalf("environment source = %q", got)
	}
	testutil.FailErr(t, "store credential", creds.Set("github", "stored-key"))
	if got := creds.CredentialSource("github"); got != "stored" {
		t.Fatalf("stored source = %q", got)
	}
}

func TestDefaultSettingsExpandsResultsOnlyKeylessWithDirect(t *testing.T) {
	stageCatalogYAML(t, `
providers:
  - id: hn
    kind: keyless
    label: HN
    hint: hn
    test_query: t
    default_endpoint: https://hn.algolia.com
    roles: [results, seeds]
    default_enabled: true
  - id: arxiv
    kind: keyless
    label: arXiv
    hint: arxiv
    test_query: t
    default_endpoint: https://export.arxiv.org
    roles: [results]
    default_enabled: true
  - id: mwmbl
    kind: keyless
    label: Mwmbl
    hint: mwmbl
    test_query: t
    default_endpoint: https://mwmbl.org
  - id: brave
    kind: keyed
    label: Brave
    hint: brave
    test_query: t
    credential_slot: brave-search
`)
	cat, err := LoadCatalog()
	testutil.FailErr(t, "LoadCatalog", err)
	cfg, openErr := OpenConfigStore(filepath.Join(t.TempDir(), "web-research-config.yaml"))
	testutil.FailErr(t, "open web research store", openErr)
	s := DefaultSettings(nil, cfg, cat)
	assertStringSetEqual(t, "enabled", []string{"direct"}, s.EnabledProviders)
	assertStringSetEqual(t, "soft", []string{"arxiv"}, s.SoftProviderIDs)
}

func TestFilterKnownProviderIDsDropsDirectBundledKeyless(t *testing.T) {
	stageCatalogYAML(t, `
providers:
  - id: arxiv
    kind: keyless
    label: arXiv
    hint: arxiv
    test_query: t
    default_endpoint: https://export.arxiv.org
    default_enabled: true
  - id: mwmbl
    kind: keyless
    label: Mwmbl
    hint: mwmbl
    test_query: t
    default_endpoint: https://mwmbl.org
  - id: brave
    kind: keyed
    label: Brave
    hint: brave
    test_query: t
    credential_slot: brave-search
`)
	cat, err := LoadCatalog()
	testutil.FailErr(t, "LoadCatalog", err)
	got := FilterKnownProviderIDs(cat, []string{"brave", "direct", "arxiv", "mwmbl", "unknown"})
	assertStringSetEqual(t, "filtered", []string{"brave", "direct", "mwmbl"}, got)
}

func TestDefaultSettingsStoredEmptyListWins(t *testing.T) {
	stageCatalogYAML(t, `
providers:
  - id: hn
    kind: keyless
    label: HN
    hint: hn
    test_query: t
    default_endpoint: https://hn.algolia.com
    default_enabled: true
`)
	cat, err := LoadCatalog()
	testutil.FailErr(t, "LoadCatalog", err)
	cfg, openErr := OpenConfigStore(filepath.Join(t.TempDir(), "web-research-config.yaml"))
	testutil.FailErr(t, "open web research store", openErr)
	testutil.FailErr(t, "ApplyPrefs", cfg.ApplyPrefs(nil, nil, nil, []string{}))
	cfg, openErr = OpenConfigStore(cfg.file.Path())
	testutil.FailErr(t, "open web research store", openErr)
	s := DefaultSettings(nil, cfg, cat)
	if len(s.EnabledProviders) != 0 {
		t.Fatalf("enabled = %v want empty", s.EnabledProviders)
	}
}
