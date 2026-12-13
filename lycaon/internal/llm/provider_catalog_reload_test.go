package llm

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestProviderCatalogReloadStagesValidationAndReplacesCleanly(t *testing.T) {
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	validV1 := `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
model_thinking:
  - models: [reload-probe-v1]
    style: effort_levels
model_cutoff:
  - models: [reload-probe-v1]
    cutoff: "2026-01"
model_prompt_cache:
  - profiles: [openai]
    models: [reload-probe-v1]
    mode: none
capacity:
  hold:
    max_holds: 2
    wait_ms: [100]
    max_wait_ms: 500
  cooldown:
    overloaded_ms: 1000
`
	testutil.FailErr(t, "write v1", os.WriteFile(localPath, []byte(validV1), 0o600))
	cat, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "load v1", err)
	t.Cleanup(func() {
		if kinds, kErr := providerkind.Load(); kErr == nil {
			if cfg, cErr := LoadProviderConfig(); cErr == nil {
				modelinfo.SetCatalogRules(kinds.ModelIDNamespaces(), cfg.ModelThinking)
				SetModelCutoffRules(cfg.ModelCutoff)
				providerprofile.SetPromptCacheRules(cfg.ModelPromptCache)
			}
		}
	})

	if _, ok := modelinfo.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "reload-probe-v1"); !ok {
		t.Fatal("v1 thinking rule not active")
	}
	if got := ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "reload-probe-v1"); got != "2026-01" {
		t.Fatalf("v1 cutoff = %q, want 2026-01", got)
	}
	openaiCache := providerprofile.PromptCachePolicy{Profile: "openai", Mode: providerprofile.PromptCacheImplicit}
	if got := openaiCache.ForModel("reload-probe-v1").Mode; got != providerprofile.PromptCacheNone {
		t.Fatalf("v1 prompt cache mode = %q, want none", got)
	}
	if cat.CapacityPolicy().HoldMax != 2 {
		t.Fatalf("v1 HoldMax = %d, want 2", cat.CapacityPolicy().HoldMax)
	}

	// 1. Failed reload (invalid local capacity) must leave ALL last valid behavior intact.
	invalidV2 := `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
model_thinking:
  - models: [reload-probe-bad]
    style: effort_levels
model_cutoff:
  - models: [reload-probe-bad]
    cutoff: "2026-02"
model_prompt_cache:
  - profiles: [openai]
    models: [reload-probe-bad]
    mode: none
capacity:
  hold:
    max_holds: -1
`
	testutil.FailErr(t, "write invalid v2", os.WriteFile(localPath, []byte(invalidV2), 0o600))
	if err := cat.Reload(); err == nil {
		t.Fatal("expected Reload error for invalid local capacity")
	}
	if _, ok := modelinfo.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "reload-probe-bad"); ok {
		t.Fatal("failed reload leaked thinking rule")
	}
	if _, ok := modelinfo.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "reload-probe-v1"); !ok {
		t.Fatal("failed reload dropped last valid thinking rule")
	}
	if got := ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "reload-probe-v1"); got != "2026-01" {
		t.Fatalf("failed reload altered cutoff = %q, want 2026-01", got)
	}
	if got := ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "reload-probe-bad"); got != "" {
		t.Fatalf("failed reload leaked cutoff = %q", got)
	}
	if got := openaiCache.ForModel("reload-probe-v1").Mode; got != providerprofile.PromptCacheNone {
		t.Fatalf("failed reload altered prompt cache mode = %q, want none", got)
	}
	if got := openaiCache.ForModel("reload-probe-bad").Mode; got != providerprofile.PromptCacheImplicit {
		t.Fatalf("failed reload leaked prompt cache mode = %q, want implicit", got)
	}
	if cat.CapacityPolicy().HoldMax != 2 {
		t.Fatalf("failed reload altered HoldMax = %d, want 2", cat.CapacityPolicy().HoldMax)
	}

	// 2. Valid replacement clears stale rules from v1 and installs v3.
	validV3 := `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
model_thinking:
  - models: [reload-probe-v3]
    style: adaptive
model_cutoff:
  - models: [reload-probe-v3]
    cutoff: "2026-03"
capacity:
  hold:
    max_holds: 3
    wait_ms: [100]
    max_wait_ms: 500
  cooldown:
    overloaded_ms: 1000
`
	testutil.FailErr(t, "write v3", os.WriteFile(localPath, []byte(validV3), 0o600))
	testutil.FailErr(t, "reload v3", cat.Reload())
	if _, ok := modelinfo.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "reload-probe-v1"); ok {
		t.Fatal("valid replacement inherited stale v1 thinking rule")
	}
	if _, ok := modelinfo.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "reload-probe-v3"); !ok {
		t.Fatal("v3 thinking rule not active")
	}
	if got := ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "reload-probe-v1"); got != "" {
		t.Fatalf("valid replacement inherited stale v1 cutoff = %q", got)
	}
	if got := ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "reload-probe-v3"); got != "2026-03" {
		t.Fatalf("v3 cutoff = %q, want 2026-03", got)
	}
	if got := openaiCache.ForModel("reload-probe-v1").Mode; got != providerprofile.PromptCacheImplicit {
		t.Fatalf("valid replacement inherited stale v1 prompt cache rule: got %q, want implicit", got)
	}
	if cat.CapacityPolicy().HoldMax != 3 {
		t.Fatalf("v3 HoldMax = %d, want 3", cat.CapacityPolicy().HoldMax)
	}
}

func TestModelInfoEmptyNamespaceDeclarationClearsStaleNamespaces(t *testing.T) {
	prevNS := modelinfo.ActiveModelIDNamespaces()
	prevThink := modelinfo.ActiveThinkingRules()
	t.Cleanup(func() { modelinfo.SetCatalogRules(prevNS, prevThink) })

	modelinfo.SetCatalogRules(
		[]providerkind.ModelIDNamespace{providerkind.ModelIDNamespaceVendorSlash},
		[]modelinfo.ThinkingRule{{Models: []string{"ns-probe"}, Style: "effort_levels"}},
	)
	if _, ok := modelinfo.MatchThinkingRule("anthropic/ns-probe"); !ok {
		t.Fatal("expected vendor_slash namespace to strip before empty replacement")
	}

	// Explicit non-nil empty namespace list must NOT inherit stale namespaces or defaults.
	modelinfo.SetCatalogRules(
		[]providerkind.ModelIDNamespace{},
		[]modelinfo.ThinkingRule{{Models: []string{"ns-probe"}, Style: "effort_levels"}},
	)
	if got := modelinfo.ActiveModelIDNamespaces(); len(got) != 0 {
		t.Fatalf("empty namespace declaration returned %v, want empty", got)
	}
	if _, ok := modelinfo.MatchThinkingRule("anthropic/ns-probe"); ok {
		t.Fatal("empty namespace declaration still stripped vendor_slash")
	}
	if _, ok := modelinfo.MatchThinkingRule("ns-probe"); !ok {
		t.Fatal("bare model ID failed under empty namespace declaration")
	}

	// Nil resets to declared defaults.
	modelinfo.SetModelIDNamespaces(nil)
	if !slices.Equal(modelinfo.ActiveModelIDNamespaces(), modelinfo.DeclaredModelIDNamespaces()) {
		t.Fatalf("nil reset = %v, want %v", modelinfo.ActiveModelIDNamespaces(), modelinfo.DeclaredModelIDNamespaces())
	}
}

func TestProviderCatalogReloadConcurrentReads(t *testing.T) {
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	validA := `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
model_thinking:
  - models: [race-probe-a]
    style: effort_levels
model_cutoff:
  - models: [race-probe-a]
    cutoff: "2026-01"
`
	validB := `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
model_thinking:
  - models: [race-probe-b]
    style: adaptive
model_cutoff:
  - models: [race-probe-b]
    cutoff: "2026-02"
`
	invalid := `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
capacity:
  hold:
    max_holds: -1
`
	testutil.FailErr(t, "write initial", os.WriteFile(localPath, []byte(validA), 0o600))
	cat, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "load initial", err)
	t.Cleanup(func() {
		if kinds, kErr := providerkind.Load(); kErr == nil {
			if cfg, cErr := LoadProviderConfig(); cErr == nil {
				modelinfo.SetCatalogRules(kinds.ModelIDNamespaces(), cfg.ModelThinking)
				SetModelCutoffRules(cfg.ModelCutoff)
				providerprofile.SetPromptCacheRules(cfg.ModelPromptCache)
			}
		}
	})

	done := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cache := providerprofile.PromptCachePolicy{Profile: "openai", Mode: providerprofile.PromptCacheImplicit}
			for {
				select {
				case <-done:
					return
				default:
					_ = cat.List()
					_ = cat.CapacityPolicy()
					_ = modelinfo.ActiveModelIDNamespaces()
					_, _ = modelinfo.MatchThinkingRule("race-probe-a")
					_, _ = modelinfo.MatchThinkingRule("race-probe-b")
					_ = ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "race-probe-a")
					_ = cache.ForModel("race-probe-a")
				}
			}
		}()
	}
	for i := range 12 {
		switch i % 3 {
		case 0:
			testutil.FailErr(t, "write B", os.WriteFile(localPath, []byte(validB), 0o600))
			testutil.FailErr(t, "reload B", cat.Reload())
		case 1:
			testutil.FailErr(t, "write invalid", os.WriteFile(localPath, []byte(invalid), 0o600))
			if err := cat.Reload(); err == nil {
				t.Fatal("expected reload error for invalid capacity")
			}
		case 2:
			testutil.FailErr(t, "write A", os.WriteFile(localPath, []byte(validA), 0o600))
			testutil.FailErr(t, "reload A", cat.Reload())
		}
	}
	close(done)
	wg.Wait()
}
