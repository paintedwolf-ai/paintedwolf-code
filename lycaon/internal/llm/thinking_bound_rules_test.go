package llm

import (
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerprofile/providerprofiletest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestValidateThinkingRequestUsesBoundCatalogRulesAcrossRuleChange(t *testing.T) {
	profile := providerprofile.Profile{
		ModelIDNamespace: providerkind.ModelIDNamespaceNone,
		Thinking:         modelinfo.ThinkStyleEffortLevels,
	}
	entry := modelinfo.Entry{
		ID:        "bound-model",
		MaxTokens: 8192,
		Thinking: &modelinfo.ThinkingCapabilities{
			State:   api.ThinkingCapabilityStateSupported,
			Efforts: []string{"low", "medium", "high"},
		},
	}
	override := modelcall.ThinkingOverride{
		ProviderID: "p1",
		Model:      "bound-model",
		Mode:       api.ThinkingModeFixed,
		Effort:     "high",
	}

	allowingThinking := []modelinfo.ThinkingRule{{
		Models: []string{"bound-model"},
		Style:  string(modelinfo.ThinkStyleEffortLevels),
	}}
	forbiddingThinking := []modelinfo.ThinkingRule{{
		Models: []string{"bound-model"},
		Style:  string(modelinfo.ThinkStyleNone),
	}}

	allowingRules := providerprofile.NewCatalogRules(nil, allowingThinking, nil, nil)
	forbiddingRules := providerprofile.NewCatalogRules(nil, forbiddingThinking, nil, nil)

	// Direction 1: bound rules allow effort; active rules later forbid it.
	providerprofiletest.Publish(t, nil, forbiddingThinking, nil, nil)

	reqAllowed := modelcall.CompletionRequest{Model: "bound-model", CatalogRules: allowingRules}
	if err := validateThinkingRequest(profile, entry, override, reqAllowed); err != nil {
		t.Fatalf("bound allowing rules refused after active rules forbade thinking: %v", err)
	}

	// Direction 2: bound rules forbid effort; active rules later allow it.
	providerprofiletest.Publish(t, nil, allowingThinking, nil, nil)
	reqForbidden := modelcall.CompletionRequest{Model: "bound-model", CatalogRules: forbiddingRules}
	if err := validateThinkingRequest(profile, entry, override, reqForbidden); err == nil {
		t.Fatal("bound forbidding rules accepted after active rules enabled thinking")
	}

	// Settings page (no bound rules on request) continues to use active rules.
	if err := validateThinkingRequest(profile, entry, override, modelcall.CompletionRequest{}); err != nil {
		t.Fatalf("unbound settings validation failed under active allowing rules: %v", err)
	}
}
