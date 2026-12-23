package providerprofiletest_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerprofile/providerprofiletest"
)

func TestPublishRestoresExactPriorSnapshotAcrossAllDomains(t *testing.T) {
	none := providerprofile.PromptCacheNone
	t.Run("restores nil modelinfo snapshot on cleanup", func(t *testing.T) {
		providerprofiletest.Publish(
			t,
			nil,
			[]modelinfo.ThinkingRule{{Models: []string{"temp-model"}, Style: string(modelinfo.ThinkStyleAdaptive)}},
			nil,
			nil,
		)
		if _, ok := modelinfo.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "temp-model"); !ok {
			t.Fatal("temp thinking rule not active")
		}
	})
	if _, ok := modelinfo.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "temp-model"); ok {
		t.Fatal("temp thinking rule leaked after cleanup")
	}

	outer := providerprofiletest.Publish(
		t,
		[]providerkind.ModelIDNamespace{providerkind.ModelIDNamespaceVendorSlash},
		[]modelinfo.ThinkingRule{{Models: []string{"outer-model"}, Style: string(modelinfo.ThinkStyleAdaptive)}},
		[]modelinfo.CutoffRule{{Models: []string{"outer-model"}, Cutoff: "2026-01"}},
		[]providerprofile.PromptCacheRule{{Profiles: []string{"openai"}, Models: []string{"outer-model"}, Mode: &none}},
	)
	if providerprofile.ActiveCatalogRules() != outer {
		t.Fatal("outer snapshot not active")
	}

	t.Run("nested publish restores outer snapshot on cleanup", func(t *testing.T) {
		inner := providerprofiletest.Publish(
			t,
			[]providerkind.ModelIDNamespace{providerkind.ModelIDNamespaceNone},
			[]modelinfo.ThinkingRule{{Models: []string{"inner-model"}, Style: string(modelinfo.ThinkStyleEffortLevels)}},
			[]modelinfo.CutoffRule{{Models: []string{"inner-model"}, Cutoff: "2026-06"}},
			[]providerprofile.PromptCacheRule{{Profiles: []string{"openai"}, Models: []string{"inner-model"}, Mode: &none}},
		)
		if providerprofile.ActiveCatalogRules() != inner {
			t.Fatal("inner snapshot not active")
		}
	})

	if got := providerprofile.ActiveCatalogRules(); got != outer {
		t.Fatalf("after nested cleanup ActiveCatalogRules() = %p, want outer %p", got, outer)
	}
	if _, ok := modelinfo.MatchThinkingRuleFor(providerkind.ModelIDNamespaceVendorSlash, "vendor/outer-model"); !ok {
		t.Fatal("outer thinking rule and namespace were not restored")
	}
	if got := providerprofile.ActiveCatalogRules().ResolveModelCutoffFor(providerkind.ModelIDNamespaceVendorSlash, "vendor/outer-model"); got != "2026-01" {
		t.Fatalf("outer cutoff = %q, want 2026-01", got)
	}
	openai := providerprofile.PromptCachePolicy{Profile: "openai", Mode: providerprofile.PromptCacheAutomaticPrefix}
	if got := openai.ForModel("outer-model").Mode; got != providerprofile.PromptCacheNone {
		t.Fatalf("outer prompt cache mode = %q, want none", got)
	}
}
