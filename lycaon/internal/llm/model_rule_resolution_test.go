package llm

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
)

func wrapWithNamespace(ns modelinfo.ModelIDNamespace, id string) string {
	switch ns {
	case modelinfo.ModelIDNamespaceFireworksAccount:
		return "accounts/fireworks/models/" + id
	case modelinfo.ModelIDNamespaceCloudflareScoped:
		return "@cf/vendor/" + id
	case modelinfo.ModelIDNamespaceVendorSlash:
		return "vendor/" + id
	case modelinfo.ModelIDNamespaceBedrockProfile:
		if strings.HasPrefix(id, "anthropic.") || strings.HasPrefix(id, "amazon.") {
			return "us." + id
		}
		return "us.anthropic." + id
	default:
		return id
	}
}

func TestShippedRuleTablesCartesianResolutionAndOrderIndependence(t *testing.T) {
	cfg, err := LoadProviderConfig()
	testutil.FailErr(t, "load bundled provider config", err)
	modelinfo.SetModelIDNamespaces(collectProviderNamespaces(cfg.Providers))

	// 1. model_thinking: exact, else longest prefix, else uniform default; order-independent.
	revThinking := slices.Clone(cfg.ModelThinking)
	slices.Reverse(revThinking)
	thinkingOracle := func(probe string) (modelinfo.ThinkingRule, bool) {
		cands := modelinfo.NamespaceLookupCandidatesAny(probe)
		for _, cand := range cands {
			for _, r := range cfg.ModelThinking {
				for _, m := range r.Models {
					if cand == strings.ToLower(strings.TrimSpace(m)) {
						return r, true
					}
				}
			}
		}
		bestLen := 0
		var best modelinfo.ThinkingRule
		for _, cand := range cands {
			for _, r := range cfg.ModelThinking {
				for _, p := range r.Prefixes {
					p = strings.ToLower(strings.TrimSpace(p))
					if strings.HasPrefix(cand, p) && len(p) > bestLen {
						bestLen = len(p)
						best = r
					}
				}
			}
		}
		if bestLen > 0 {
			return best, true
		}
		return modelinfo.ThinkingRule{}, false
	}

	var thinkingTokens []string
	for _, r := range cfg.ModelThinking {
		thinkingTokens = append(thinkingTokens, r.Models...)
		thinkingTokens = append(thinkingTokens, r.Prefixes...)
	}
	for _, tok := range thinkingTokens {
		probes := []string{
			tok,
			tok + "-20260101",
			tok[:max(1, len(tok)-1)],
			"unrelated-" + tok,
		}
		for _, ns := range modelinfo.DeclaredModelIDNamespaces {
			probes = append(probes, wrapWithNamespace(ns, tok))
		}
		for _, probe := range probes {
			want, wantOK := thinkingOracle(probe)
			got, gotOK := modelinfo.MatchThinkingRuleIn(probe, cfg.ModelThinking)
			if gotOK != wantOK || got.Style != want.Style || got.AlwaysOn != want.AlwaysOn || got.DefaultOn != want.DefaultOn {
				t.Fatalf("thinking probe %q: got (%+v, %v), want (%+v, %v)", probe, got, gotOK, want, wantOK)
			}
			rev, revOK := modelinfo.MatchThinkingRuleIn(probe, revThinking)
			if revOK != gotOK || rev.Style != got.Style || rev.AlwaysOn != got.AlwaysOn || rev.DefaultOn != got.DefaultOn {
				t.Fatalf("thinking probe %q order-dependent", probe)
			}
		}
	}

	// 2. model_prompt_cache: exact, else longest prefix, else profile default; order-independent.
	revCache := slices.Clone(cfg.ModelPromptCache)
	slices.Reverse(revCache)
	profileNamespace := make(map[string]modelinfo.ModelIDNamespace)
	for _, p := range cfg.Providers {
		if p.PromptCacheProfile != "" && p.ModelIDNamespace != modelinfo.ModelIDNamespaceNone {
			profileNamespace[p.PromptCacheProfile] = p.ModelIDNamespace
		}
	}
	for _, rule := range cfg.ModelPromptCache {
		tokens := append(slices.Clone(rule.Models), rule.Prefixes...)
		for _, profileName := range rule.Profiles {
			base := cfg.PromptCacheProfiles[profileName]
			base.Profile = profileName
			base.ModelIDNamespace = profileNamespace[profileName]
			for _, tok := range tokens {
				probes := []string{tok, tok + "-suffix", tok[:max(1, len(tok)-1)], "unrelated-" + tok}
				if profileName == "bedrock" {
					probes = append(probes, "us."+tok)
				}
				for _, probe := range probes {
					providerprofile.SetPromptCacheRules(cfg.ModelPromptCache)
					got := base.ForModel(probe)
					providerprofile.SetPromptCacheRules(revCache)
					rev := base.ForModel(probe)
					if got != rev {
						t.Fatalf("prompt cache profile %q probe %q order-dependent: %+v vs %+v", profileName, probe, got, rev)
					}
				}
			}
		}
	}
	providerprofile.SetPromptCacheRules(nil)
}

func TestProviderKindModelIDNamespacesResolveIdenticallyToBareIDs(t *testing.T) {
	cfg, err := LoadProviderConfig()
	testutil.FailErr(t, "load bundled provider config", err)
	windows, err := modelinfo.LoadModelContextWindows()
	testutil.FailErr(t, "load bundled context windows", err)
	modelinfo.SetModelIDNamespaces(collectProviderNamespaces(cfg.Providers))
	withThinkingRules(t, cfg.ModelThinking)
	setCutoffRules(t, []CutoffRule{
		{Models: []string{"gpt-5.6-sol"}, Cutoff: "2026-01"},
		{Prefixes: []string{"claude-sonnet-4"}, Cutoff: "2025-09"},
		{Prefixes: []string{"kimi-k2p6"}, Cutoff: "2025-11"},
		{Prefixes: []string{"gpt-oss-120b"}, Cutoff: "2025-08"},
	})

	catalogIDs := []string{
		"claude-sonnet-4-6",
		"kimi-k2p6",
		"kimi-k2p7-code",
		"kimi-k2-instruct",
		"gpt-oss-120b",
		"glm-5.3-flash",
		"gpt-5.6-sol",
		"gemini-2.5-pro",
		"qwen3-32b",
		"unlisted-model-x",
	}

	for _, p := range cfg.Providers {
		for _, bare := range catalogIDs {
			namespaced := wrapWithNamespace(p.ModelIDNamespace, bare)
			bareThink, bareThinkOK := modelinfo.MatchThinkingRuleFor(p.ModelIDNamespace, bare)
			nsThink, nsThinkOK := modelinfo.MatchThinkingRuleFor(p.ModelIDNamespace, namespaced)
			if bareThinkOK != nsThinkOK || bareThink.Style != nsThink.Style || bareThink.AlwaysOn != nsThink.AlwaysOn {
				t.Fatalf("kind %q ns %q model %q -> %q thinking mismatch: (%+v,%v) vs (%+v,%v)",
					p.Kind, p.ModelIDNamespace, bare, namespaced, nsThink, nsThinkOK, bareThink, bareThinkOK)
			}
			bareWin, bareWinOK := windows.LookupFor(p.ModelIDNamespace, bare)
			nsWin, nsWinOK := windows.LookupFor(p.ModelIDNamespace, namespaced)
			if bareWinOK != nsWinOK || bareWin != nsWin {
				t.Fatalf("kind %q ns %q model %q -> %q window mismatch: (%d,%v) vs (%d,%v)",
					p.Kind, p.ModelIDNamespace, bare, namespaced, nsWin, nsWinOK, bareWin, bareWinOK)
			}
			if bareCut, nsCut := ResolveModelCutoffFor(p.ModelIDNamespace, bare), ResolveModelCutoffFor(p.ModelIDNamespace, namespaced); bareCut != nsCut {
				t.Fatalf("kind %q ns %q model %q -> %q cutoff mismatch: %q vs %q",
					p.Kind, p.ModelIDNamespace, bare, namespaced, nsCut, bareCut)
			}
		}
	}
}

func TestNoneNamespaceProviderDoesNotInheritForeignNamespaces(t *testing.T) {
	cfg, err := LoadProviderConfig()
	testutil.FailErr(t, "load bundled provider config", err)
	windows, err := modelinfo.LoadModelContextWindows()
	testutil.FailErr(t, "load bundled context windows", err)
	withThinkingRules(t, cfg.ModelThinking)
	setCutoffRules(t, []CutoffRule{{Prefixes: []string{"claude-sonnet-4"}, Cutoff: "2025-09"}})
	providerprofile.SetPromptCacheRules(cfg.ModelPromptCache)
	t.Cleanup(func() { providerprofile.SetPromptCacheRules(nil) })

	foreignIDs := []string{
		"accounts/fireworks/models/kimi-k2p7-code",
		"@cf/openai/gpt-oss-120b",
		"anthropic/claude-sonnet-4-6",
		"us.anthropic.claude-sonnet-4-5-20250929-v1:0",
	}

	// 1. Thinking: provider with ModelIDNamespaceNone (OpenAI) does not strip foreign namespaces.
	openaiProfile := providerprofile.OpenAIVendor()
	for _, id := range foreignIDs {
		if _, ok := modelinfo.MatchThinkingRuleFor(openaiProfile.ModelIDNamespace, id); ok {
			t.Fatalf("none namespace matched thinking rule for foreign ID %q", id)
		}
		if mt := modelcall.ResolveModelThinking(openaiProfile, modelinfo.Entry{}, id); mt.AlwaysOn || mt.Style != openaiProfile.Thinking {
			t.Fatalf("OpenAI profile inherited foreign thinking rule for %q: %+v", id, mt)
		}
	}

	// 2. Prompt cache: OpenAI policy (ModelIDNamespaceNone) does not strip vendor/ for gpt-5.6-sol.
	openaiCache := cfg.PromptCacheProfiles["openai"]
	openaiCache.Profile = "openai"
	openaiCache.ModelIDNamespace = modelinfo.ModelIDNamespaceNone
	if got := openaiCache.ForModel("openai/gpt-5.6-sol"); got.Marker != providerprofile.PromptCacheMarkerNone {
		t.Fatalf("OpenAI prompt cache stripped foreign vendor prefix: %+v", got)
	}

	// 3. Cutoff: ModelIDNamespaceNone does not strip foreign namespaces.
	for _, id := range foreignIDs {
		if got := ResolveModelCutoffFor(modelinfo.ModelIDNamespaceNone, id); got != "" {
			t.Fatalf("none namespace matched cutoff %q for foreign ID %q", got, id)
		}
	}

	// 4. Context window via ResolveTrueWindow with a known Registry provider declaring none.
	reg := newTestRegistry()
	reg.snapshot.Store(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers: map[string]modelcall.Provider{
			"openai-direct": &captureProvider{id: "openai-direct"},
			"fireworks-1":   &captureProvider{id: "fireworks-1"},
		},
		Entries: map[string]CatalogEntry{
			"openai-direct": {ID: "openai-direct", Kind: "openai", ModelIDNamespace: modelinfo.ModelIDNamespaceNone},
			"fireworks-1":   {ID: "fireworks-1", Kind: "fireworks", ModelIDNamespace: modelinfo.ModelIDNamespaceFireworksAccount},
		},
	}))
	win, src := ResolveTrueWindow(ModelPolicy{Coordinator: ModelRef{ProviderID: "openai-direct", Model: "accounts/fireworks/models/kimi-k2p7-code"}}, reg, windows, compaction.DefaultCompactionConfig())
	if src != WindowResolveFallback || win != windows.FallbackTrueWindow {
		t.Fatalf("openai-direct resolved foreign fireworks ID to (%d, %q), want fallback", win, src)
	}
	fwWin, fwSrc := ResolveTrueWindow(ModelPolicy{Coordinator: ModelRef{ProviderID: "fireworks-1", Model: "accounts/fireworks/models/kimi-k2p7-code"}}, reg, windows, compaction.DefaultCompactionConfig())
	if fwSrc != WindowResolveMatchTable || fwWin != 262144 {
		t.Fatalf("fireworks-1 resolved own namespaced ID to (%d, %q), want (262144, match_table)", fwWin, fwSrc)
	}

	// 5. Model-only fallback APIs still strip declared provider namespaces when no provider is known.
	if _, ok := modelinfo.MatchThinkingRule("accounts/fireworks/models/kimi-k2p7-code"); !ok {
		t.Fatal("model-only thinking fallback failed to strip declared fireworks namespace")
	}
	if got := ResolveModelCutoff("anthropic/claude-sonnet-4-6"); got != "2025-09" {
		t.Fatalf("model-only cutoff fallback = %q, want 2025-09", got)
	}
	if n, ok := windows.Lookup("accounts/fireworks/models/kimi-k2p7-code"); !ok || n != 262144 {
		t.Fatalf("model-only window fallback = (%d, %v), want (262144, true)", n, ok)
	}
}

func TestLocalModelRulesOverrideShippedAndSkipLegacyMatchWithDiagnostic(t *testing.T) {
	cfg, err := LoadProviderConfig()
	testutil.FailErr(t, "load bundled provider config", err)

	// 1. For every shipped thinking rule, a local rule with the same exact ID
	// or prefix overrides the shipped rule via ProviderCatalog.Reload.
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	for i, shipped := range cfg.ModelThinking {
		var keyLine, probe string
		if len(shipped.Models) > 0 {
			probe = shipped.Models[0]
			keyLine = "    models: [" + probe + "]"
		} else {
			probe = shipped.Prefixes[0]
			keyLine = "    prefixes: [" + probe + "]"
		}
		overrideStyle := string(modelinfo.ThinkStyleNone)
		if shipped.Style == string(modelinfo.ThinkStyleNone) {
			overrideStyle = string(modelinfo.ThinkStyleBooleanThink)
		}
		localYAML := "providers: []\nmodel_thinking:\n  - style: " + overrideStyle + "\n" + keyLine + "\n"
		writeProvidersLocal(t, localPath, []byte(localYAML))
		cat, err := NewProviderCatalogAt(localPath)
		if err != nil {
			t.Fatalf("rule %d (%s): Reload failed: %v", i, probe, err)
		}
		if diags := cat.Diagnostics(); len(diags) != 0 {
			t.Fatalf("rule %d (%s): unexpected diagnostics %+v", i, probe, diags)
		}
		got, ok := modelinfo.MatchThinkingRule(probe)
		if !ok || got.Style != overrideStyle {
			t.Fatalf("rule %d (%s): local override did not win: got (%+v, %v), want style %q", i, probe, got, ok, overrideStyle)
		}
	}

	// 2. Local prompt cache override wins over shipped rule for the same prefix.
	localCacheYAML := `providers: []
model_prompt_cache:
  - profiles: [openai]
    prefixes: ["gpt-5.6"]
    mode: none
`
	writeProvidersLocal(t, localPath, []byte(localCacheYAML))
	cat, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "reload local prompt cache override", err)
	if len(cat.Diagnostics()) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", cat.Diagnostics())
	}
	openaiPolicy := cfg.PromptCacheProfiles["openai"]
	openaiPolicy.Profile = "openai"
	if got := openaiPolicy.ForModel("gpt-5.6-sol"); got.Mode != providerprofile.PromptCacheNone {
		t.Fatalf("local prompt cache override lost: %+v", got)
	}

	// 3. Local rules written with retired `match:` are skipped with a typed
	// settings diagnostic naming models:/prefixes:, while every other local
	// rule, shipped rule, and provider loads cleanly.
	legacyLocalYAML := `providers:
  - id: custom-local
    kind: openai-compatible
    base_url: http://127.0.0.1:8080/v1
    models: []
model_thinking:
  - match: ["legacy-model"]
    style: none
  - models: ["kept-local-model"]
    style: boolean_think
model_cutoff:
  - match: ["legacy-cutoff"]
    cutoff: "2025-01"
  - models: ["kept-cutoff-model"]
    cutoff: "2026-02"
model_prompt_cache:
  - profiles: [openai]
    match: ["legacy-cache"]
    mode: none
  - profiles: [openai]
    models: ["kept-cache-model"]
    mode: none
`
	writeProvidersLocal(t, localPath, []byte(legacyLocalYAML))
	cat, err = NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "reload with legacy local match rules must succeed", err)

	diags := cat.Diagnostics()
	if len(diags) != 3 {
		t.Fatalf("diagnostics = %+v, want 3 legacy match diagnostics", diags)
	}
	wantTables := []string{"model_thinking", "model_cutoff", "model_prompt_cache"}
	for i, d := range diags {
		if d.Code != DiagnosticLegacyModelMatchRule || d.Table != wantTables[i] || d.Index != 0 {
			t.Fatalf("diag[%d] = %+v, want code=%q table=%q index=0", i, d, DiagnosticLegacyModelMatchRule, wantTables[i])
		}
		if !strings.Contains(d.Message, "models:") || !strings.Contains(d.Message, "prefixes:") {
			t.Fatalf("diag[%d].Message = %q, want models:/prefixes: guidance", i, d.Message)
		}
	}

	if _, ok := cat.Get("custom-local"); !ok {
		t.Fatal("local provider failed to load alongside legacy match rules")
	}
	if _, ok := modelinfo.MatchThinkingRule("legacy-model"); ok {
		t.Fatal("skipped legacy thinking rule still matched")
	}
	if got, ok := modelinfo.MatchThinkingRule("kept-local-model"); !ok || got.Style != string(modelinfo.ThinkStyleBooleanThink) {
		t.Fatalf("kept local thinking rule = (%+v, %v)", got, ok)
	}
	if got := ResolveModelCutoff("legacy-cutoff"); got != "" {
		t.Fatalf("skipped legacy cutoff rule matched: %q", got)
	}
	if got := ResolveModelCutoff("kept-cutoff-model"); got != "2026-02" {
		t.Fatalf("kept local cutoff rule = %q, want 2026-02", got)
	}
	if got := openaiPolicy.ForModel("legacy-cache"); got.Mode != providerprofile.PromptCacheAutomaticPrefix {
		t.Fatalf("skipped legacy prompt cache rule applied: %+v", got)
	}
	if got := openaiPolicy.ForModel("kept-cache-model"); got.Mode != providerprofile.PromptCacheNone {
		t.Fatalf("kept local prompt cache rule = %+v, want none", got)
	}
	// Shipped rules remain active.
	if got, ok := modelinfo.MatchThinkingRule("claude-sonnet-4-6"); !ok || got.Style != string(modelinfo.ThinkStyleAdaptive) {
		t.Fatalf("shipped thinking rule lost after legacy local skip: (%+v, %v)", got, ok)
	}
}

func TestDecodeProviderConfigRejectsUnknownModelIDNamespace(t *testing.T) {
	_, err := decodeProviderConfig([]byte("providers:\n  - id: p\n    kind: openai\n    model_id_namespace: bogus\n    models: []\n"))
	if err == nil || !strings.Contains(err.Error(), "unknown model_id_namespace") {
		t.Fatalf("err = %v, want unknown model_id_namespace", err)
	}
}
