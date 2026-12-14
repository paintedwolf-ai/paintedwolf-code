package llm

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
)

func withThinkingRules(t *testing.T, rules []modelinfo.ThinkingRule) {
	t.Helper()
	providerprofile.PublishCatalogRules(nil, rules, nil, nil)
	t.Cleanup(func() { providerprofile.PublishCatalogRules(nil, nil, nil, nil) })
}

func bundledThinkingRules(t *testing.T) []modelinfo.ThinkingRule {
	t.Helper()
	cfg, err := LoadProviderConfig()
	if err != nil {
		t.Fatalf("load bundled providers: %v", err)
	}
	return cfg.ModelThinking
}

func TestBundledModelThinkingRulesValid(t *testing.T) {
	rules := bundledThinkingRules(t)
	if len(rules) == 0 {
		t.Fatal("bundled providers.yaml has no model_thinking rules")
	}
	if err := modelinfo.ValidateThinkingRules(rules); err != nil {
		t.Fatalf("bundled rules invalid: %v", err)
	}
}

func TestParseThinkStyleCoversAllConstants(t *testing.T) {
	// Parser ↔ enum drift guard: every declared style string must parse.
	for _, style := range []modelinfo.ThinkStyle{
		modelinfo.ThinkStyleNone, modelinfo.ThinkStyleEffortLevels, modelinfo.ThinkStyleThinkingType,
		modelinfo.ThinkStyleBooleanThink, modelinfo.ThinkStyleBudgetTokens, modelinfo.ThinkStyleAdaptive,
	} {
		got, ok := modelinfo.ParseThinkStyle(string(style))
		if !ok || got != style {
			t.Fatalf("parseThinkStyle(%q) = (%q, %v)", style, got, ok)
		}
	}
	if _, ok := modelinfo.ParseThinkStyle("bogus"); ok {
		t.Fatal("parseThinkStyle accepted an unknown style")
	}
	for _, policy := range []modelinfo.ContinuationPolicy{
		modelinfo.ContinuationPolicyDefault, modelinfo.ContinuationPolicyRetainBlocks,
		modelinfo.ContinuationPolicyRequireFields, modelinfo.ContinuationPolicyStripReasoning,
		modelinfo.ContinuationPolicyToolLoopOnly,
	} {
		got, ok := modelinfo.ParseContinuationPolicy(string(policy))
		if !ok || got != policy {
			t.Fatalf("ParseContinuationPolicy(%q) = (%q, %v)", policy, got, ok)
		}
	}
	if _, ok := modelinfo.ParseContinuationPolicy("bogus"); ok {
		t.Fatal("ParseContinuationPolicy accepted an unknown policy")
	}
}

func TestValidateThinkingRulesRejectsBadRules(t *testing.T) {
	if err := modelinfo.ValidateThinkingRules([]modelinfo.ThinkingRule{{Prefixes: []string{"x"}, Style: "bogus"}}); err == nil {
		t.Fatal("unknown style accepted")
	}
	if err := modelinfo.ValidateThinkingRules([]modelinfo.ThinkingRule{{Style: "none"}}); err == nil {
		t.Fatal("empty models and prefixes accepted")
	}
	if err := modelinfo.ValidateThinkingRules([]modelinfo.ThinkingRule{{Prefixes: []string{" "}, Style: "none"}}); err == nil {
		t.Fatal("blank prefix accepted")
	}
	if err := modelinfo.ValidateThinkingRules([]modelinfo.ThinkingRule{{Models: []string{" "}, Style: "none"}}); err == nil {
		t.Fatal("blank model accepted")
	}
	if err := modelinfo.ValidateThinkingRules([]modelinfo.ThinkingRule{{LegacyMatch: []string{"x"}, Style: "none"}}); err == nil {
		t.Fatal("legacy match accepted")
	}
	if err := modelinfo.ValidateThinkingRules([]modelinfo.ThinkingRule{{Prefixes: []string{"x"}, Style: "budget_tokens", DefaultOn: true}}); err == nil {
		t.Fatal("default_on accepted for a non-adaptive protocol")
	}
	if err := modelinfo.ValidateThinkingRules([]modelinfo.ThinkingRule{{Prefixes: []string{"x"}, Style: "adaptive", ContinuationPolicy: "bogus"}}); err == nil {
		t.Fatal("unknown continuation_policy accepted")
	}
}

func profileForKind(t *testing.T, kind string, base providerprofile.Profile) providerprofile.Profile {
	t.Helper()
	spec, ok := providerkind.Lookup(kind)
	if !ok {
		t.Fatalf("unknown provider kind %q", kind)
	}
	base.ModelIDNamespace = spec.ModelIDNamespace
	return base
}

func TestResolveModelThinkingFamilyRuleOnAggregator(t *testing.T) {
	withThinkingRules(t, bundledThinkingRules(t))

	// Family rules override the transport's thinking defaults.
	profile := profileForKind(t, "fireworks", providerprofile.Fireworks())
	mt := modelcall.ResolveModelThinking(profile, modelinfo.Entry{}, "accounts/fireworks/models/kimi-k2p6")
	if mt.Style != modelinfo.ThinkStyleThinkingType || mt.AlwaysOn {
		t.Fatalf("kimi-k2p6 = %+v want thinking_type", mt)
	}

	// Code requires reasoning even when a utility requests it disabled.
	mt = modelcall.ResolveModelThinking(profile, modelinfo.Entry{}, "accounts/fireworks/models/kimi-k2p7-code")
	if mt.Style != modelinfo.ThinkStyleThinkingType || !mt.AlwaysOn {
		t.Fatalf("kimi-k2p7-code = %+v want always-on thinking_type", mt)
	}

	// The instruct line has no reasoning mode at all.
	mt = modelcall.ResolveModelThinking(profileForKind(t, "together", providerprofile.Together()), modelinfo.Entry{}, "moonshotai/Kimi-K2-Instruct")
	if mt.Style != modelinfo.ThinkStyleNone {
		t.Fatalf("kimi instruct = %+v want none", mt)
	}

	// gpt-oss keeps the effort vocabulary.
	mt = modelcall.ResolveModelThinking(profileForKind(t, "cloudflare-workers-ai", providerprofile.CloudflareWorkersAI()), modelinfo.Entry{}, "@cf/openai/gpt-oss-120b")
	if mt.Style != modelinfo.ThinkStyleEffortLevels {
		t.Fatalf("gpt-oss = %+v want effort_levels", mt)
	}
}

func TestResolveModelThinkingTransportConstraint(t *testing.T) {
	withThinkingRules(t, bundledThinkingRules(t))

	// Budget controls project to the gateway reasoning object.
	mt := modelcall.ResolveModelThinking(providerprofile.Openrouter(), modelinfo.Entry{}, "anthropic/claude-sonnet-4-6")
	if mt.Style != modelinfo.ThinkStyleReasoningObject {
		t.Fatalf("claude on openrouter = %+v want reasoning_object fallback", mt)
	}

	// Provider-managed adaptive thinking is preserved.
	mt = modelcall.ResolveModelThinking(providerprofile.Anthropic(), modelinfo.Entry{}, "claude-sonnet-4-6")
	if mt.Style != modelinfo.ThinkStyleAdaptive || mt.ContinuationPolicy != modelinfo.ContinuationPolicyRequireFields {
		t.Fatalf("claude on anthropic = %+v want adaptive with require_fields", mt)
	}

	// Native boolean thinking remains transport-specific.
	mt = modelcall.ResolveModelThinking(providerprofile.Ollama(), modelinfo.Entry{}, "kimi-k2p6:cloud")
	if mt.Style != modelinfo.ThinkStyleBooleanThink {
		t.Fatalf("kimi on ollama = %+v want boolean_think fallback", mt)
	}
}

func TestResolveModelThinkingPrecedence(t *testing.T) {
	withThinkingRules(t, []modelinfo.ThinkingRule{
		{Prefixes: []string{"mymodel"}, Style: "thinking_type", AlwaysOn: true},
	})
	profile := providerprofile.OpenAI()

	// Per-model entry override beats the family rule on style but still
	// inherits the family always-on quirk.
	mt := modelcall.ResolveModelThinking(profile, modelinfo.Entry{ThinkStyle: "effort_levels"}, "mymodel-v2")
	if mt.Style != modelinfo.ThinkStyleEffortLevels || !mt.AlwaysOn {
		t.Fatalf("entry override = %+v want effort_levels always-on", mt)
	}

	// Entry always_on merges with rule-less models.
	mt = modelcall.ResolveModelThinking(profile, modelinfo.Entry{ThinkingAlwaysOn: true}, "other-model")
	if mt.Style != modelinfo.ThinkStyleEffortLevels || !mt.AlwaysOn {
		t.Fatalf("entry always-on = %+v", mt)
	}

	// No rule, no entry: transport default.
	mt = modelcall.ResolveModelThinking(profile, modelinfo.Entry{}, "plain-model")
	if mt.Style != modelinfo.ThinkStyleEffortLevels || mt.AlwaysOn {
		t.Fatalf("default = %+v", mt)
	}
}

func TestResolveModelThinkingExactAndLongestPrefixWins(t *testing.T) {
	withThinkingRules(t, []modelinfo.ThinkingRule{
		{Prefixes: []string{"model"}, Style: "thinking_type"},
		{Prefixes: []string{"model-special"}, Style: "none"},
		{Models: []string{"model-special-exact"}, Style: "effort_levels"},
	})
	profile := providerprofile.OpenAI()
	if mt := modelcall.ResolveModelThinking(profile, modelinfo.Entry{}, "model-special-exact"); mt.Style != modelinfo.ThinkStyleEffortLevels {
		t.Fatalf("exact rule lost: %+v", mt)
	}
	if mt := modelcall.ResolveModelThinking(profile, modelinfo.Entry{}, "model-special-1"); mt.Style != modelinfo.ThinkStyleNone {
		t.Fatalf("longest prefix rule lost: %+v", mt)
	}
	if mt := modelcall.ResolveModelThinking(profile, modelinfo.Entry{}, "model-generic-1"); mt.Style != modelinfo.ThinkStyleThinkingType {
		t.Fatalf("shorter prefix rule lost: %+v", mt)
	}
	if mt := modelcall.ResolveModelThinking(profile, modelinfo.Entry{}, "other-model-1"); mt.Style != modelinfo.ThinkStyleEffortLevels {
		t.Fatalf("substring must not match: %+v", mt)
	}
}

func wrapWithNamespace(ns providerkind.ModelIDNamespace, id string) string {
	switch ns {
	case providerkind.ModelIDNamespaceFireworksAccount:
		return "accounts/fireworks/models/" + id
	case providerkind.ModelIDNamespaceCloudflareScoped:
		return "@cf/vendor/" + id
	case providerkind.ModelIDNamespaceVendorSlash:
		return "vendor/" + id
	case providerkind.ModelIDNamespaceBedrockProfile:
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
	kinds, err := providerkind.Load()
	testutil.FailErr(t, "load provider kinds", err)
	providerprofile.PublishCatalogRules(kinds.ModelIDNamespaces(), cfg.ModelThinking, cfg.ModelCutoff, cfg.ModelPromptCache)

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
		for _, ns := range modelinfo.DeclaredModelIDNamespaces() {
			probes = append(probes, wrapWithNamespace(ns, tok))
		}
		for _, probe := range probes {
			want, wantOK := thinkingOracle(probe)
			got, gotOK := modelinfo.NewCatalogSnapshot(nil, cfg.ModelThinking, nil).MatchThinkingRule(probe)
			if gotOK != wantOK || got.Style != want.Style || got.AlwaysOn != want.AlwaysOn || got.DefaultOn != want.DefaultOn {
				t.Fatalf("thinking probe %q: got (%+v, %v), want (%+v, %v)", probe, got, gotOK, want, wantOK)
			}
			rev, revOK := modelinfo.NewCatalogSnapshot(nil, revThinking, nil).MatchThinkingRule(probe)
			if revOK != gotOK || rev.Style != got.Style || rev.AlwaysOn != got.AlwaysOn || rev.DefaultOn != got.DefaultOn {
				t.Fatalf("thinking probe %q order-dependent", probe)
			}
		}
	}

	// 2. model_prompt_cache: exact, else longest prefix, else profile default; order-independent.
	revCache := slices.Clone(cfg.ModelPromptCache)
	slices.Reverse(revCache)
	profileNamespace := make(map[string]providerkind.ModelIDNamespace)
	for _, p := range cfg.Providers {
		if p.PromptCacheProfile != "" && p.ModelIDNamespace != providerkind.ModelIDNamespaceNone {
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
					providerprofile.PublishCatalogRules(nil, cfg.ModelThinking, cfg.ModelCutoff, cfg.ModelPromptCache)
					got := base.ForModel(probe)
					providerprofile.PublishCatalogRules(nil, nil, nil, revCache)
					rev := base.ForModel(probe)
					if got != rev {
						t.Fatalf("prompt cache profile %q probe %q order-dependent: %+v vs %+v", profileName, probe, got, rev)
					}
				}
			}
		}
	}
	providerprofile.PublishCatalogRules(nil, nil, nil, nil)
}

func TestProviderKindModelIDNamespacesResolveIdenticallyToBareIDs(t *testing.T) {
	cfg, err := LoadProviderConfig()
	testutil.FailErr(t, "load bundled provider config", err)
	kinds, err := providerkind.Load()
	testutil.FailErr(t, "load provider kinds", err)
	windows, err := modelinfo.LoadModelContextWindows()
	testutil.FailErr(t, "load bundled context windows", err)
	providerprofile.PublishCatalogRules(kinds.ModelIDNamespaces(), cfg.ModelThinking, cfg.ModelCutoff, cfg.ModelPromptCache)
	withThinkingRules(t, cfg.ModelThinking)
	setCutoffRules(t, []modelinfo.CutoffRule{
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
			if bareCut, nsCut := providerprofile.ActiveCatalogRules().ResolveModelCutoffFor(p.ModelIDNamespace, bare), providerprofile.ActiveCatalogRules().ResolveModelCutoffFor(p.ModelIDNamespace, namespaced); bareCut != nsCut {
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
	setCutoffRules(t, []modelinfo.CutoffRule{{Prefixes: []string{"claude-sonnet-4"}, Cutoff: "2025-09"}})
	providerprofile.PublishCatalogRules(nil, cfg.ModelThinking, cfg.ModelCutoff, cfg.ModelPromptCache)
	t.Cleanup(func() { providerprofile.PublishCatalogRules(nil, nil, nil, nil) })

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
	openaiCache.ModelIDNamespace = providerkind.ModelIDNamespaceNone
	if got := openaiCache.ForModel("openai/gpt-5.6-sol"); got.Marker != providerprofile.PromptCacheMarkerNone {
		t.Fatalf("OpenAI prompt cache stripped foreign vendor prefix: %+v", got)
	}

	// 3. Cutoff: ModelIDNamespaceNone does not strip foreign namespaces.
	for _, id := range foreignIDs {
		if got := providerprofile.ActiveCatalogRules().ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, id); got != "" {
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
			"openai-direct": {ID: "openai-direct", Kind: "openai", PromptCache: providerprofile.PromptCachePolicy{ModelIDNamespace: providerkind.ModelIDNamespaceNone}},
			"fireworks-1":   {ID: "fireworks-1", Kind: "fireworks", PromptCache: providerprofile.PromptCachePolicy{ModelIDNamespace: providerkind.ModelIDNamespaceFireworksAccount}},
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
	if _, ok := modelinfo.ActiveCatalogSnapshot().MatchThinkingRule("accounts/fireworks/models/kimi-k2p7-code"); !ok {
		t.Fatal("model-only thinking fallback failed to strip declared fireworks namespace")
	}
	if got := providerprofile.ActiveCatalogRules().ResolveModelCutoffFor(providerkind.ModelIDNamespaceVendorSlash, "anthropic/claude-sonnet-4-6"); got != "2025-09" {
		t.Fatalf("vendor_slash cutoff = %q, want 2025-09", got)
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
		got, ok := modelinfo.ActiveCatalogSnapshot().MatchThinkingRule(probe)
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
	if _, ok := modelinfo.ActiveCatalogSnapshot().MatchThinkingRule("legacy-model"); ok {
		t.Fatal("skipped legacy thinking rule still matched")
	}
	if got, ok := modelinfo.ActiveCatalogSnapshot().MatchThinkingRule("kept-local-model"); !ok || got.Style != string(modelinfo.ThinkStyleBooleanThink) {
		t.Fatalf("kept local thinking rule = (%+v, %v)", got, ok)
	}
	if got := providerprofile.ActiveCatalogRules().ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "legacy-cutoff"); got != "" {
		t.Fatalf("skipped legacy cutoff rule matched: %q", got)
	}
	if got := providerprofile.ActiveCatalogRules().ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "kept-cutoff-model"); got != "2026-02" {
		t.Fatalf("kept local cutoff rule = %q, want 2026-02", got)
	}
	if got := openaiPolicy.ForModel("legacy-cache"); got.Mode != providerprofile.PromptCacheAutomaticPrefix {
		t.Fatalf("skipped legacy prompt cache rule applied: %+v", got)
	}
	if got := openaiPolicy.ForModel("kept-cache-model"); got.Mode != providerprofile.PromptCacheNone {
		t.Fatalf("kept local prompt cache rule = %+v, want none", got)
	}
	// Shipped rules remain active.
	if got, ok := modelinfo.ActiveCatalogSnapshot().MatchThinkingRule("claude-sonnet-4-6"); !ok || got.Style != string(modelinfo.ThinkStyleAdaptive) {
		t.Fatalf("shipped thinking rule lost after legacy local skip: (%+v, %v)", got, ok)
	}
}

func TestDecodeProviderConfigRejectsUnknownModelIDNamespace(t *testing.T) {
	_, err := decodeProviderConfig([]byte("providers:\n  - id: p\n    kind: openai\n    model_id_namespace: bogus\n    models: []\n"))
	if err == nil || !strings.Contains(err.Error(), "unknown model_id_namespace") {
		t.Fatalf("err = %v, want unknown model_id_namespace", err)
	}
}

func TestAuthoritativeModelIDNamespaceAcrossKindsAndWindowPrecedence(t *testing.T) {
	kinds, err := providerkind.Load()
	testutil.FailErr(t, "load provider kinds", err)
	cfg, err := LoadProviderConfig()
	testutil.FailErr(t, "load provider config", err)
	windows, err := modelinfo.LoadModelContextWindows()
	testutil.FailErr(t, "load model context windows", err)
	if windows.FallbackTrueWindow != 32768 {
		t.Fatalf("FallbackTrueWindow = %d, want unified 32768", windows.FallbackTrueWindow)
	}

	// 1. Every shipped provider template inherits its kind's namespace without duplicating it in providers.yaml.
	for _, p := range cfg.Providers {
		if p.ModelIDNamespaceSet {
			t.Fatalf("shipped provider %q duplicated model_id_namespace in providers.yaml", p.ID)
		}
		kindSpec, ok := kinds.Lookup(providerEntryKind(p))
		if !ok {
			t.Fatalf("shipped provider %q has undeclared kind %q", p.ID, p.Kind)
		}
		if p.ModelIDNamespace != kindSpec.ModelIDNamespace || p.PromptCache.ModelIDNamespace != kindSpec.ModelIDNamespace {
			t.Fatalf("provider %q namespace = (%q, cache=%q), want %q", p.ID, p.ModelIDNamespace, p.PromptCache.ModelIDNamespace, kindSpec.ModelIDNamespace)
		}
	}

	// 2. Registry-created adapters carry the authoritative kind namespace, including explicit none overrides.
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	localYAML := `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
  - id: compat-default
    kind: openai-compatible
    base_url: http://127.0.0.1:8080/v1
  - id: compat-none
    kind: openai-compatible
    base_url: http://127.0.0.1:8081/v1
    model_id_namespace: none
  - id: litellm-1
    kind: litellm-proxy
    base_url: http://127.0.0.1:4000/v1
  - id: ollama-1
    kind: ollama
    base_url: http://127.0.0.1:11434
`
	testutil.FailErr(t, "write local providers", os.WriteFile(localPath, []byte(localYAML), 0o600))
	cat, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "load catalog", err)

	wantNS := map[string]providerkind.ModelIDNamespace{
		"openai-1":       providerkind.ModelIDNamespaceNone,
		"compat-default": providerkind.ModelIDNamespaceVendorSlash,
		"compat-none":    providerkind.ModelIDNamespaceNone,
		"litellm-1":      providerkind.ModelIDNamespaceVendorSlash,
		"ollama-1":       providerkind.ModelIDNamespaceNone,
	}
	providers := make(map[string]modelcall.Provider, len(wantNS))
	entries := make(map[string]CatalogEntry, len(wantNS))
	for id, want := range wantNS {
		entry, ok := cat.Get(id)
		if !ok {
			t.Fatalf("missing catalog entry %q", id)
		}
		p, err := newProviderForEntry(t.Context(), entry, "test-key", entry.HTTPRetry, nil, nil, nil)
		testutil.FailErr(t, "build provider "+id, err)
		if got := p.Profile().ModelIDNamespace; got != want {
			t.Fatalf("registry-created %q Profile().ModelIDNamespace = %q, want %q", id, got, want)
		}
		providers[id] = p
		entries[id] = entry
	}
	reg := newTestRegistry()
	reg.snapshot.Store(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers: providers,
		Entries:   entries,
	}))
	for id, want := range wantNS {
		got, known := reg.ProviderNamespace(id)
		if !known || got != want {
			t.Fatalf("Registry.ProviderNamespace(%q) = (%q, %v), want (%q, true)", id, got, known, want)
		}
	}

	// 3. Combined window precedence: explicit > model_entry > namespace-scoped match_table > unified 32768 fallback.
	if w, src := ResolveTrueWindow(ModelPolicy{Coordinator: ModelRef{ProviderID: "litellm-1", Model: "anthropic/claude-sonnet-4-6"}}, reg, windows, compaction.CompactionConfig{WindowSource: compaction.WindowSourceExplicit, ModelContextWindow: 99000}); w != 99000 || src != WindowResolveExplicit {
		t.Fatalf("explicit window = (%d, %q), want (99000, explicit)", w, src)
	}
	if w, src := ResolveTrueWindow(ModelPolicy{Coordinator: ModelRef{ProviderID: "litellm-1", Model: "anthropic/claude-sonnet-4-6"}}, reg, windows, compaction.DefaultCompactionConfig()); w != 200000 || src != WindowResolveMatchTable {
		t.Fatalf("litellm-1 vendor_slash match = (%d, %q), want (200000, match_table)", w, src)
	}
	if w, src := ResolveTrueWindow(ModelPolicy{Coordinator: ModelRef{ProviderID: "compat-none", Model: "anthropic/claude-sonnet-4-6"}}, reg, windows, compaction.DefaultCompactionConfig()); w != 32768 || src != WindowResolveFallback {
		t.Fatalf("compat-none explicit none must not strip vendor_slash: got (%d, %q), want (32768, fallback)", w, src)
	}
	if w, src := ResolveTrueWindow(ModelPolicy{Coordinator: ModelRef{ProviderID: "ollama-1", Model: "unknown-local-model"}}, reg, windows, compaction.DefaultCompactionConfig()); w != 32768 || src != WindowResolveFallback {
		t.Fatalf("ollama-1 unknown fallback = (%d, %q), want (32768, fallback)", w, src)
	}
	if w, src := ResolveTrueWindow(ModelPolicy{Coordinator: ModelRef{ProviderID: "openai-1", Model: "unknown-cloud-model"}}, reg, windows, compaction.DefaultCompactionConfig()); w != 32768 || src != WindowResolveFallback {
		t.Fatalf("openai-1 unknown fallback = (%d, %q), want (32768, fallback)", w, src)
	}
}
