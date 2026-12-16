package llm

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/catalogruntime"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestProviderFeaturesMetaPromptCache(t *testing.T) {
	reg, err := fixtureRegistry(t,
		mustTestProviderCatalog(t,
			CatalogEntry{ID: "anthropic", Kind: "anthropic", BaseURL: "https://api.anthropic.com"},
			CatalogEntry{ID: "ollama", Kind: "ollama", BaseURL: "http://127.0.0.1:11434"},
			CatalogEntry{ID: "fireworks", Kind: "fireworks", BaseURL: "https://api.fireworks.ai/inference/v1"},
		),
		credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age")), nil,
	)
	if err == nil {
		reg.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	cases := map[string]string{
		"anthropic": string(providerprofile.PromptCacheExplicitBreakpoints),
		"ollama":    string(providerprofile.PromptCacheLocalKV),
		"fireworks": string(providerprofile.PromptCacheAutomaticPrefix),
	}
	for id, want := range cases {
		meta := providerFeaturesFromSnapshot(reg.snapshot.Load(), id)
		if meta.PromptCache != want {
			t.Fatalf("%s prompt_cache = %q, want %q", id, meta.PromptCache, want)
		}
	}
	if meta := providerFeaturesFromSnapshot(reg.snapshot.Load(), "missing-provider"); meta.PromptCache != string(providerprofile.PromptCacheNone) {
		t.Fatalf("unknown provider prompt_cache = %q, want none", meta.PromptCache)
	}
}

func TestRegistryListCachedReusesSnapshot(t *testing.T) {
	reg, err := fixtureRegistry(t,
		mustTestProviderCatalog(t,
			CatalogEntry{ID: "ollama", Kind: "ollama", BaseURL: "http://127.0.0.1:11434"},
		),
		credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age")), nil,
	)
	if err == nil {
		reg.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	first := reg.ListCached(t.Context()).Providers
	second := reg.ListCached(t.Context()).Providers
	if len(first) != len(second) {
		t.Fatalf("len first=%d second=%d", len(first), len(second))
	}
	reg.InvalidateListCache()
	if len(reg.ListCached(t.Context()).Providers) != len(first) {
		t.Fatal("expected same provider count after cache invalidate")
	}
}

// Empty provider lists remain JSON arrays.
func TestRegistryListCachedEmptyStaysArray(t *testing.T) {
	reg := newTestRegistry()
	reg.listCache = catalogruntime.NewSnapshotCache(providerListCacheTTL, cloneProviderList)
	// Exercise cache fill and clone paths.
	for attempt := range 2 {
		list := reg.ListCached(t.Context()).Providers
		if list == nil {
			t.Fatalf("attempt %d: ListCached returned nil, want empty slice", attempt)
		}
		encoded, err := json.Marshal(list)
		if err != nil {
			testutil.FailErr(t, "marshal provider list", err)
		}
		if string(encoded) != "[]" {
			t.Fatalf("attempt %d: wire payload = %s, want []", attempt, encoded)
		}
	}
}

func TestRegistryListCachedServesStaleWhileRefreshing(t *testing.T) {
	reg, err := fixtureRegistry(t,
		mustTestProviderCatalog(t,
			CatalogEntry{ID: "ollama", Kind: "ollama", BaseURL: "http://127.0.0.1:11434"},
		),
		credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age")), nil,
	)
	if err == nil {
		reg.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	warm := reg.ListCached(t.Context()).Providers
	if len(warm) == 0 {
		t.Fatal("expected warm list")
	}
	reg.listCache.Expire()

	stale := reg.ListCached(t.Context()).Providers
	if len(stale) != len(warm) {
		t.Fatalf("stale len=%d warm=%d", len(stale), len(warm))
	}
	// Background refresh should repopulate without blocking this call.
	testutil.WaitFor(t, "the list cache refreshes in the background", func() bool {
		_, _, fresh, _ := reg.listCache.Read()
		return fresh
	})
}

func TestWorkerChildCompactionConfigTightensBudget(t *testing.T) {
	base := compaction.DefaultCompactionConfig()
	got := compaction.WorkerChildCompactionConfig(base)
	if got.HardCeilingTokens >= base.HardCeilingTokens {
		t.Fatalf("worker ceiling = %d want < %d", got.HardCeilingTokens, base.HardCeilingTokens)
	}
	if got.KeepRecentMessages > 16 {
		t.Fatalf("worker keep-recent = %d want <= 16", got.KeepRecentMessages)
	}
}

func TestRegistryCachesProviderMembershipAndWarningsTogether(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "providers.local.yaml")
	writeProvidersLocal(t, path, []byte(`providers:
  - id: linked
    kind: openai-compatible
    base_url: http://127.0.0.1:8080/v1
    models: []
model_thinking:
  - match: [part]
    style: none
`))
	catalog, err := NewProviderCatalogAt(path)
	testutil.FailErr(t, "load device settings", err)
	reg, err := fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(root, "credential-vault.age")), nil)
	testutil.FailErr(t, "initialize registry", err)
	reg.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	warm := reg.ListCached(ctx)
	providerMetaByID(t, warm.Providers, "linked")
	if len(warm.ModelRuleWarnings) != 1 {
		t.Fatal("missing device repair notice")
	}
	warm.ModelRuleWarnings[0].Index = 9
	_, _, _, generation := reg.listCache.Read()
	writeProvidersLocal(t, path, []byte("providers: []\n"))
	testutil.FailErr(t, "repair device file", catalog.Reload())
	before := reg.ListCached(ctx)
	providerMetaByID(t, before.Providers, "linked")
	if len(before.ModelRuleWarnings) != 1 || before.ModelRuleWarnings[0].Index != 0 {
		t.Fatal("cached listing observed a different generation or mutable warning")
	}
	testutil.FailErr(t, "publish repair", reg.Reload(ctx))
	if reg.listCache.Store(before, generation) {
		t.Fatal("late refresh reinstalled an old generation")
	}
	after := reg.ListCached(ctx)
	if len(after.ModelRuleWarnings) != 0 {
		t.Fatal("repaired generation retained a warning")
	}
	for _, entry := range after.Providers {
		if entry.ID == "linked" {
			t.Fatal("repaired generation retained an old member")
		}
	}
}
