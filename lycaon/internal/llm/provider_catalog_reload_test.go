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
provider_capacity:
  hold:
    max_holds: 2
    wait_ms: [100, 200]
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
				modelinfo.PublishCatalogSnapshot(kinds.ModelIDNamespaces(), cfg.ModelThinking, cfg.ModelCutoff, providerprofile.ClonePromptCacheRules(cfg.ModelPromptCache))
			}
		}
	})

	if _, ok := modelinfo.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "reload-probe-v1"); !ok {
		t.Fatal("v1 thinking rule not active")
	}
	if got := modelinfo.ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "reload-probe-v1"); got != "2026-01" {
		t.Fatalf("v1 cutoff = %q, want 2026-01", got)
	}
	openaiCache := providerprofile.PromptCachePolicy{Profile: "openai", Mode: providerprofile.PromptCacheAutomaticPrefix}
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
provider_capacity:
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
	if got := modelinfo.ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "reload-probe-v1"); got != "2026-01" {
		t.Fatalf("failed reload altered cutoff = %q, want 2026-01", got)
	}
	if got := modelinfo.ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "reload-probe-bad"); got != "" {
		t.Fatalf("failed reload leaked cutoff = %q", got)
	}
	if got := openaiCache.ForModel("reload-probe-v1").Mode; got != providerprofile.PromptCacheNone {
		t.Fatalf("failed reload altered prompt cache mode = %q, want none", got)
	}
	if got := openaiCache.ForModel("reload-probe-bad").Mode; got != providerprofile.PromptCacheAutomaticPrefix {
		t.Fatalf("failed reload leaked prompt cache mode = %q, want automatic_prefix", got)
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
provider_capacity:
  hold:
    max_holds: 3
    wait_ms: [100, 200, 300]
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
	if got := modelinfo.ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "reload-probe-v3"); got != "2026-03" {
		t.Fatalf("v3 cutoff = %q, want 2026-03", got)
	}
	if got := openaiCache.ForModel("reload-probe-v1").Mode; got != providerprofile.PromptCacheAutomaticPrefix {
		t.Fatalf("valid replacement inherited stale v1 prompt cache rule: got %q, want automatic_prefix", got)
	}
	if cat.CapacityPolicy().HoldMax != 3 {
		t.Fatalf("v3 HoldMax = %d, want 3", cat.CapacityPolicy().HoldMax)
	}
}

func TestModelInfoEmptyNamespaceDeclarationClearsStaleNamespaces(t *testing.T) {
	prevSnap := modelinfo.ActiveCatalogSnapshot()
	t.Cleanup(func() {
		if prevSnap != nil {
			modelinfo.PublishCatalogSnapshot(prevSnap.ActiveNamespaces(), modelinfo.ActiveThinkingRules(), modelinfo.ActiveCutoffRules(), prevSnap.PromptCacheRules())
		}
	})

	modelinfo.PublishCatalogSnapshot(
		[]providerkind.ModelIDNamespace{providerkind.ModelIDNamespaceVendorSlash},
		[]modelinfo.ThinkingRule{{Models: []string{"ns-probe"}, Style: "effort_levels"}},
		nil, nil,
	)
	if _, ok := modelinfo.MatchThinkingRule("anthropic/ns-probe"); !ok {
		t.Fatal("expected vendor_slash namespace to strip before empty replacement")
	}

	// Explicit non-nil empty namespace list must NOT inherit stale namespaces or defaults.
	modelinfo.PublishCatalogSnapshot(
		[]providerkind.ModelIDNamespace{},
		[]modelinfo.ThinkingRule{{Models: []string{"ns-probe"}, Style: "effort_levels"}},
		nil, nil,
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

const (
	reloadRaceRevA = `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
model_thinking:
  - models: [race-probe]
    style: effort_levels
model_cutoff:
  - models: [race-probe]
    cutoff: "2026-01"
model_prompt_cache:
  - profiles: [openai]
    models: [race-probe]
    mode: none
provider_capacity:
  hold:
    max_holds: 2
    wait_ms: [100, 200]
    max_wait_ms: 500
  cooldown:
    overloaded_ms: 1000
`
	reloadRaceRevB = `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
model_thinking:
  - models: [race-probe]
    style: adaptive
model_cutoff:
  - models: [race-probe]
    cutoff: "2026-02"
model_prompt_cache:
  - profiles: [openai]
    models: [race-probe]
    mode: local_kv
provider_capacity:
  hold:
    max_holds: 3
    wait_ms: [100, 200, 300]
    max_wait_ms: 500
  cooldown:
    overloaded_ms: 1000
`
	// reloadRaceRevC removes all local overrides (thinking, cutoff, prompt_cache, capacity).
	reloadRaceRevC = `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
`
	reloadRaceRejected = `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
model_thinking:
  - models: [race-probe]
    style: budget_tokens
model_cutoff:
  - models: [race-probe]
    cutoff: "2026-09"
model_prompt_cache:
  - profiles: [openai]
    models: [race-probe]
    mode: none
provider_capacity:
  hold:
    max_holds: -1
`
)

func TestProviderCatalogReloadConcurrentReads(t *testing.T) {
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	testutil.FailErr(t, "write revA", os.WriteFile(localPath, []byte(reloadRaceRevA), 0o600))
	cat, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "load revA", err)
	t.Cleanup(func() {
		if kinds, kErr := providerkind.Load(); kErr == nil {
			if cfg, cErr := LoadProviderConfig(); cErr == nil {
				modelinfo.PublishCatalogSnapshot(kinds.ModelIDNamespaces(), cfg.ModelThinking, cfg.ModelCutoff, providerprofile.ClonePromptCacheRules(cfg.ModelPromptCache))
			}
		}
	})

	type observedTuple struct {
		hasThink   bool
		thinkStyle string
		cutoff     string
		cacheMode  providerprofile.PromptCacheStyle
		holdMax    int
		hasNS      bool
	}
	defaultHoldMax := DefaultCapacityPolicy().HoldMax
	validTuples := map[observedTuple]string{
		{hasThink: true, thinkStyle: "effort_levels", cutoff: "2026-01", cacheMode: providerprofile.PromptCacheNone, holdMax: 2, hasNS: true}:      "revA",
		{hasThink: true, thinkStyle: "adaptive", cutoff: "2026-02", cacheMode: providerprofile.PromptCacheLocalKV, holdMax: 3, hasNS: true}:        "revB",
		{hasThink: false, thinkStyle: "", cutoff: "", cacheMode: providerprofile.PromptCacheAutomaticPrefix, holdMax: defaultHoldMax, hasNS: true}: "revC",
	}
	readTuple := func() observedTuple {
		rev := cat.Revision()
		if rev == nil {
			t.Error("Revision() returned nil after load")
			return observedTuple{}
		}
		think, ok := rev.MatchThinkingRule("anthropic/race-probe")
		cutoff := rev.ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "race-probe")
		cache := rev.PromptCacheForModel(providerprofile.PromptCachePolicy{Profile: "openai", Mode: providerprofile.PromptCacheAutomaticPrefix}, "race-probe")
		return observedTuple{
			hasThink:   ok,
			thinkStyle: think.Style,
			cutoff:     cutoff,
			cacheMode:  cache.Mode,
			holdMax:    rev.Capacity.HoldMax,
			hasNS:      slices.Contains(rev.Namespaces(), providerkind.ModelIDNamespaceVendorSlash),
		}
	}

	var (
		mu       sync.Mutex
		seenRevs = make(map[string]int)
		badTuple *observedTuple
		started  sync.WaitGroup
		wg       sync.WaitGroup
	)
	done := make(chan struct{})
	const readers = 4
	started.Add(readers)
	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			first := true
			for {
				got := readTuple()
				mu.Lock()
				if name, ok := validTuples[got]; ok {
					seenRevs[name]++
				} else if badTuple == nil {
					cp := got
					badTuple = &cp
				}
				mu.Unlock()
				if first {
					first = false
					started.Done()
				}
				select {
				case <-done:
					return
				default:
				}
			}
		}()
	}
	started.Wait()

	steps := []struct {
		name    string
		yaml    string
		wantErr bool
	}{
		{"rejected-after-A", reloadRaceRejected, true},
		{"revB", reloadRaceRevB, false},
		{"rejected-after-B", reloadRaceRejected, true},
		{"revC-overrides-removed", reloadRaceRevC, false},
		{"rejected-after-C", reloadRaceRejected, true},
		{"revA-again", reloadRaceRevA, false},
		{"revB-again", reloadRaceRevB, false},
		{"revC-final", reloadRaceRevC, false},
	}
	for _, step := range steps {
		testutil.FailErr(t, "write "+step.name, os.WriteFile(localPath, []byte(step.yaml), 0o600))
		err := cat.Reload()
		if step.wantErr {
			if err == nil {
				t.Fatalf("%s: expected reload error, got nil", step.name)
			}
			continue
		}
		testutil.FailErr(t, "reload "+step.name, err)
		got := readTuple()
		name, ok := validTuples[got]
		if !ok {
			t.Fatalf("post-%s tuple invalid: %+v", step.name, got)
		}
		mu.Lock()
		seenRevs[name]++
		mu.Unlock()
	}
	close(done)
	wg.Wait()

	if badTuple != nil {
		t.Fatalf("concurrent reader observed mixed or rejected revision tuple: %+v", *badTuple)
	}
	for _, want := range []string{"revA", "revB", "revC"} {
		if seenRevs[want] == 0 {
			t.Fatalf("never observed valid complete revision %s (seen=%v)", want, seenRevs)
		}
	}
}
