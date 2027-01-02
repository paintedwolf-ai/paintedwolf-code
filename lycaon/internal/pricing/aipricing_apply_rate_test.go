package pricing_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/pricing"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestAIPricingMissingNullAndZeroThroughApplyRate(t *testing.T) {
	payload := []byte(`{
		"data": [
			{"provider_slug":"openai","model_name":"missing-out","metric":"input_token","unit":"per_1m_tokens","price_numeric":10,"currency":"USD"},
			{"provider_slug":"openai","model_name":"missing-out","metric":"output_token","unit":"per_1m_tokens","currency":"USD"},
			{"provider_slug":"openai","model_name":"null-out","metric":"input_token","unit":"per_1m_tokens","price_numeric":10,"currency":"USD"},
			{"provider_slug":"openai","model_name":"null-out","metric":"output_token","unit":"per_1m_tokens","price_numeric":null,"currency":"USD"},
			{"provider_slug":"openai","model_name":"free-out","metric":"input_token","unit":"per_1m_tokens","price_numeric":10,"currency":"USD"},
			{"provider_slug":"openai","model_name":"free-out","metric":"output_token","unit":"per_1m_tokens","price_numeric":0,"currency":"USD"}
		],
		"limit": 100,
		"offset": 0
	}`)

	reg, err := pricing.NewRegistryFromConfig(context.Background(), pricing.SourcesConfig{
		Sources: []pricing.SourceConfig{{
			ID:    "ai-pricing-fyi",
			Kind:  "ai-pricing-fyi",
			Label: "ai-pricing.fyi",
			URL:   "https://ai-pricing.example/api/prices",
		}},
	}, pricing.RegistryOptions{
		CacheDir: t.TempDir(),
		GetBytes: func(context.Context, string) ([]byte, error) { return payload, nil },
	})
	testutil.FailErr(t, "NewRegistryFromConfig", err)

	table, err := reg.Refresh(context.Background(), "ai-pricing-fyi")
	testutil.FailErr(t, "Refresh", err)

	usage := cost.TokenUsage{PromptTokens: 1000, CompletionTokens: 500}

	missingRate := table.Rates[pricing.RateKey{Kind: "openai", ModelID: "missing-out"}]
	missingEst := cost.ApplyRate(missingRate, usage)
	if !missingEst.Unpriced || missingEst.UnpricedTokens != 500 || missingEst.PricedTokens != 1000 {
		t.Fatalf("missing output price estimate = %+v, want Unpriced=true UnpricedTokens=500 PricedTokens=1000", missingEst)
	}

	nullRate := table.Rates[pricing.RateKey{Kind: "openai", ModelID: "null-out"}]
	nullEst := cost.ApplyRate(nullRate, usage)
	if !nullEst.Unpriced || nullEst.UnpricedTokens != 500 || nullEst.PricedTokens != 1000 {
		t.Fatalf("null output price estimate = %+v, want Unpriced=true UnpricedTokens=500 PricedTokens=1000", nullEst)
	}

	freeRate := table.Rates[pricing.RateKey{Kind: "openai", ModelID: "free-out"}]
	freeEst := cost.ApplyRate(freeRate, usage)
	if freeEst.Unpriced || freeEst.UnpricedTokens != 0 || freeEst.PricedTokens != 1500 {
		t.Fatalf("explicit zero output price estimate = %+v, want Unpriced=false UnpricedTokens=0 PricedTokens=1500", freeEst)
	}
}
