package modeladmin

import (
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestProviderModelUpdateRetainsContinuationPolicy(t *testing.T) {
	existing := []modelinfo.Entry{{
		ID:                 "m1",
		ContinuationPolicy: "strict",
		MaxTokens:          4096,
	}}
	got := providerModelUpdate(wire.ProviderModelConfig{ID: "m1", ContextLength: 128000}, modelinfo.ModelCapabilities{}, existing)
	if got.ContinuationPolicy != "strict" {
		t.Fatalf("ContinuationPolicy = %q, want strict", got.ContinuationPolicy)
	}
	if got.MaxTokens != 4096 {
		t.Fatalf("MaxTokens = %d, want 4096", got.MaxTokens)
	}
}
