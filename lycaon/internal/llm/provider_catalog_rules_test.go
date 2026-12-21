package llm

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestLocalRulePublicationOverridesShippedSelectors(t *testing.T) {
	prevCatalog := providerprofile.ActiveCatalogRules()
	t.Cleanup(func() { providerprofile.PublishCatalogSnapshot(prevCatalog) })
	cfg, err := LoadProviderConfig()
	testutil.FailErr(t, "load bundled provider config", err)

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
		_, err = NewProviderCatalogAt(localPath)
		if err != nil {
			t.Fatalf("rule %d (%s): Reload failed: %v", i, probe, err)
		}
		got, ok := modelinfo.ActiveCatalogSnapshot().MatchThinkingRule(probe)
		if !ok || got.Style != overrideStyle {
			t.Fatalf("rule %d (%s): local override did not win: got (%+v, %v), want style %q", i, probe, got, ok, overrideStyle)
		}
	}

	localCacheYAML := `providers: []
model_prompt_cache:
  - profiles: [openai]
    prefixes: ["gpt-5.6"]
    mode: none
`
	writeProvidersLocal(t, localPath, []byte(localCacheYAML))
	_, err = NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "reload local prompt cache override", err)
	openaiPolicy := cfg.PromptCacheProfiles["openai"]
	openaiPolicy.Profile = "openai"
	if got := openaiPolicy.ForModel("gpt-5.6-sol"); got.Mode != providerprofile.PromptCacheNone {
		t.Fatalf("local prompt cache override lost: %+v", got)
	}

}

func TestDeviceModelRulesRetainOnlySupportedSelectors(t *testing.T) {
	prevCatalog := providerprofile.ActiveCatalogRules()
	t.Cleanup(func() { providerprofile.PublishCatalogSnapshot(prevCatalog) })
	cfg, err := LoadProviderConfig()
	testutil.FailErr(t, "load shipped settings", err)
	openaiPolicy := cfg.PromptCacheProfiles["openai"]
	openaiPolicy.Profile = "openai"
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	legacyLocalYAML := `providers:
  - id: custom-local
    kind: openai-compatible
    base_url: http://127.0.0.1:8080/v1
    models: []
model_thinking:
  - models: ["first-local-model"]
    style: none
  - match: ["legacy-model"]
    models: ["legacy-model"]
    style: none
  - match: []
    models: ["otherwise-active"]
    style: none
  - match: null
    models: ["null-match"]
    style: none
  - models: ["kept-local-model"]
    style: boolean_think
model_cutoff:
  - match: ["legacy-cutoff"]
    prefixes: ["legacy-cutoff"]
    cutoff: "2025-01"
  - match: ["substring"]
    cutoff: "2025-01"
  - match: null
    models: ["null-cutoff"]
    cutoff: "2025-01"
  - models: ["kept-cutoff-model"]
    cutoff: "2026-02"
model_prompt_cache:
  - profiles: [openai]
    match: ["legacy-cache"]
    exact: ["legacy-cache"]
    mode: none
  - profiles: [openai]
    match: null
    exact: ["null-substring"]
    mode: none
  - profiles: [openai]
    exact: null
    prefixes: ["null-cache"]
    mode: none
  - profiles: [openai]
    exact: [" Kept-Cache-Model "]
    mode: none
`
	writeProvidersLocal(t, localPath, []byte(legacyLocalYAML))
	cat, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "reload with legacy local match rules must succeed", err)

	want := []api.ModelRuleWarning{
		{Table: api.ModelRuleTableModelThinking, Index: 1, Reason: api.ModelRuleWarningReasonUnsupportedSubstring},
		{Table: api.ModelRuleTableModelThinking, Index: 2, Reason: api.ModelRuleWarningReasonUnsupportedSubstring},
		{Table: api.ModelRuleTableModelThinking, Index: 3, Reason: api.ModelRuleWarningReasonUnsupportedSubstring},
		{Table: api.ModelRuleTableModelCutoff, Index: 0, Reason: api.ModelRuleWarningReasonUnsupportedSubstring},
		{Table: api.ModelRuleTableModelCutoff, Index: 1, Reason: api.ModelRuleWarningReasonUnsupportedSubstring},
		{Table: api.ModelRuleTableModelCutoff, Index: 2, Reason: api.ModelRuleWarningReasonUnsupportedSubstring},
		{Table: api.ModelRuleTableModelPromptCache, Index: 0, Reason: api.ModelRuleWarningReasonUnsupportedSubstring},
		{Table: api.ModelRuleTableModelPromptCache, Index: 1, Reason: api.ModelRuleWarningReasonUnsupportedSubstring},
		{Table: api.ModelRuleTableModelPromptCache, Index: 2, Reason: api.ModelRuleWarningReasonEmptyExact},
	}
	if got := cat.ModelRuleWarnings(); !slices.Equal(got, want) {
		t.Fatalf("rule warnings %+v, want %+v", got, want)
	}
	cat.ModelRuleWarnings()[0].Index = 9
	if got := cat.ModelRuleWarnings(); !slices.Equal(got, want) {
		t.Fatal("a reader changed the published rule warnings")
	}
	pinned := cat.currentState().rules
	for _, ns := range pinned.ActiveNamespaces() {
		id := wrapWithNamespace(ns, "kept-cache-model")
		candidates := modelinfo.NamespaceLookupCandidatesFor(ns, " "+strings.ToUpper(id)+" ")
		if len(candidates) == 0 || candidates[0] != id {
			t.Fatalf("%v: raw candidate missing from %q", ns, candidates)
		}
		policy := openaiPolicy
		policy.ModelIDNamespace = ns
		if id != "kept-cache-model" && pinned.PromptCacheForModel(policy, id).Mode != providerprofile.PromptCacheAutomaticPrefix {
			t.Errorf("%v: whole-ID selector broadened to %s", ns, id)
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
	checkSkipped := func() {
		t.Helper()
		rules := cat.currentState().rules
		if _, ok := rules.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "null-match"); ok || rules.ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "null-cutoff") != "" {
			t.Fatal("null match activated a different model selector")
		}
		for _, id := range []string{"null-substring", "null-cache-v2"} {
			if got := rules.PromptCacheForModel(openaiPolicy, id); got.Mode != providerprofile.PromptCacheAutomaticPrefix {
				t.Errorf("inactive cache selector changed policy for %s", id)
			}
		}
	}
	checkSkipped()
	if removed, err := cat.Remove("custom-local"); err != nil || !removed {
		t.Fatalf("remove local provider: removed=%v, error=%v", removed, err)
	}
	testutil.FailErr(t, "reload after provider edit", cat.Reload())
	checkSkipped()
	if first, ok := cat.currentState().rules.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "first-local-model"); !ok || first.Style != string(modelinfo.ThinkStyleNone) {
		t.Fatal("edit lost selector before the skipped rule")
	}
	if _, ok := cat.currentState().rules.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "kept-local-model"); !ok {
		t.Fatal("edit lost selector after the skipped rule")
	}
	if _, ok := modelinfo.ActiveCatalogSnapshot().MatchThinkingRule("otherwise-active"); ok || !slices.Equal(cat.ModelRuleWarnings(), want) {
		t.Error("empty match key lost during unrelated provider edit")
	}
	if openaiPolicy.ForModel("kept-cache-model").Mode != providerprofile.PromptCacheNone || openaiPolicy.ForModel("legacy-cache").Mode != providerprofile.PromptCacheAutomaticPrefix {
		t.Fatal("editing a provider changed the effective selectors")
	}
	// Shipped rules remain active.
	if got, ok := modelinfo.ActiveCatalogSnapshot().MatchThinkingRule("claude-sonnet-4-6"); !ok || got.Style != string(modelinfo.ThinkStyleAdaptive) {
		t.Fatalf("shipped thinking rule lost after legacy local skip: (%+v, %v)", got, ok)
	}
	writeProvidersLocal(t, localPath, []byte("providers: []\n"))
	testutil.FailErr(t, "replace device rules", cat.Reload())
	if repaired := cat.ModelRuleWarnings(); repaired == nil || len(repaired) != 0 || pinned.PromptCacheForModel(openaiPolicy, "kept-cache-model").Mode != providerprofile.PromptCacheNone || openaiPolicy.ForModel("kept-cache-model").Mode != providerprofile.PromptCacheAutomaticPrefix {
		t.Fatal("catalog refresh failed to isolate the pinned device selectors")
	}
}

func TestLocalModelRulesDoNotRelaxOtherSelectorValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "providers.local.yaml")
	prevCatalog := providerprofile.ActiveCatalogRules()
	t.Cleanup(func() { providerprofile.PublishCatalogSnapshot(prevCatalog) })
	for table, field := range map[string]string{"model_thinking": "style: none", "model_cutoff": "cutoff: \"2025-01\""} {
		for _, mixed := range []string{"", "    match: [example]\n"} {
			valid := "providers: []\n" + table + ":\n  - models: [example]\n    " + field + "\n" + mixed
			writeProvidersLocal(t, path, []byte(valid))
			_, err := NewProviderCatalogAt(path)
			testutil.FailErr(t, "load supported settings", err)
			for _, value := range []string{"[example]", "null"} {
				writeProvidersLocal(t, path, []byte(valid+"    exact: "+value+"\n"))
				if _, err := NewProviderCatalogAt(path); err == nil {
					t.Errorf("unsupported exact selector %s accepted in %s", value, table)
				}
			}
		}
	}
}

func TestShippedModelSelectorsMustBeDeclared(t *testing.T) {
	for _, tc := range []struct{ table, policy string }{
		{"model_thinking", "style: none"},
		{"model_cutoff", "cutoff: \"2025-01\""},
		{"model_prompt_cache", "profiles: [default]"},
	} {
		t.Run(tc.table, func(t *testing.T) {
			base := "providers: []\nprompt_cache_profiles:\n  default: {mode: none}\n" + tc.table + ":\n  - models: [supported]\n    " + tc.policy + "\n"
			stageShipProviders(t, base)
			_, err := LoadProviderConfig()
			testutil.FailErr(t, "load declared shipped rule", err)
			for _, key := range []string{"match", "exact"} {
				for _, value := range []string{"[unsupported]", "null", "[]"} {
					t.Run(key+value, func(t *testing.T) {
						stageShipProviders(t, base+"    "+key+": "+value+"\n")
						if _, err := LoadProviderConfig(); err == nil {
							t.Fatal("shipped catalog accepted a device-only selector")
						}
					})
				}
			}
		})
	}
}
