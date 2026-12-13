package llm

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestUtilityCallsPolicyOverridesEnvDefault(t *testing.T) {
	prev := SetUtilityCallsPolicy(UtilityCallsDefault)
	defer SetUtilityCallsPolicy(prev)

	t.Setenv("LYCAON_DEV", "1")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_LLM_MANUAL", "")

	if ProviderUtilityCallsEnabled() {
		t.Fatal("default policy should respect LYCAON_LLM_MOCK=1")
	}
	SetUtilityCallsPolicy(UtilityCallsEnabled)
	if !ProviderUtilityCallsEnabled() {
		t.Fatal("UtilityCallsEnabled must permit utility calls even under LYCAON_LLM_MOCK=1")
	}
	SetUtilityCallsPolicy(UtilityCallsDisabled)
	t.Setenv("LYCAON_LLM_MOCK", "")
	if ProviderUtilityCallsEnabled() {
		t.Fatal("UtilityCallsDisabled must disable utility calls even without mock env")
	}
}

func TestUtilityRequestStampsProducerKindAndPreservesPurpose(t *testing.T) {
	r := &RegistrySummarizer{
		Purpose:      "compaction",
		ProducerKind: modelcall.ProducerCompactionInitial,
	}
	ctx := modelcall.WithSessionProducerKind(context.Background(), modelcall.ProducerCompactionRetry)
	req := r.utilityRequest(ctx, modelcall.CompletionRequest{})
	if req.Debug.Purpose != "compaction" {
		t.Fatalf("Purpose = %q want compaction", req.Debug.Purpose)
	}
	if req.Debug.ProducerKind != modelcall.ProducerCompactionRetry {
		t.Fatalf("ProducerKind = %q want compaction_retry", req.Debug.ProducerKind)
	}
}

func TestUtilityResidualBudgetRefusesBeforeProviderSend(t *testing.T) {
	provider := &namedStubProvider{id: "tiny-lite"}
	reg := newTestRegistry()
	reg.catalog = &ProviderCatalog{
		entries: map[string]CatalogEntry{
			"tiny-lite": {
				ID:     "tiny-lite",
				Models: []modelinfo.Entry{{ID: "tiny-model", ContextLength: 2048, MaxTokens: 512}},
			},
		},
	}
	testutil.FailErr(t, "register tiny-lite", reg.Register(provider))
	sum := &RegistrySummarizer{
		Registry:     reg,
		Purpose:      "warm_seed",
		ProducerKind: modelcall.ProducerWarmSeed,
		Class:        UtilityClassOverlay,
	}
	hugePrompt := strings.Repeat("oversized utility payload segment ", 400)
	_, err := sum.completeUtility(context.Background(), provider, "tiny-model", modelcall.CompletionRequest{
		Model:     "tiny-model",
		MaxTokens: 256,
		Messages:  []api.Message{{Role: api.MessageRoleUser, Content: hugePrompt}},
	})
	var tooSmall *failure.ProviderContextTooSmallError
	if !errors.As(err, &tooSmall) {
		t.Fatalf("completeUtility err = %v, want ProviderContextTooSmallError", err)
	}
	if provider.calls != 0 {
		t.Fatalf("provider.calls = %d, want 0 before send refusal", provider.calls)
	}
}
