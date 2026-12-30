package pricing

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFeedPreservesExplicitZeroAndMissingPrices(t *testing.T) {
	for _, parse := range []struct {
		name  string
		parse func(*testing.T, []byte) (RateTable, error)
		body  string
	}{
		{"models-dev", fixtureRateTable, `{"openai":{"models":{"free":{"cost":{"input":0,"output":0,"cache_read":0}},"partial":{"cost":{"input":1}}}}}`},
		{"litellm", func(_ *testing.T, body []byte) (RateTable, error) { return ParseLitellm(body) }, `{"free":{"litellm_provider":"openai","input_cost_per_token":0,"output_cost_per_token":0,"cache_read_input_token_cost":0},"partial":{"litellm_provider":"openai","input_cost_per_token":1}}`},
	} {
		t.Run(parse.name, func(t *testing.T) {
			table, err := parse.parse(t, []byte(parse.body))
			testutil.FailErr(t, "parse rate presence", err)
			free := table.Rates[RateKey{Kind: "openai", ModelID: "free"}]
			partial := table.Rates[RateKey{Kind: "openai", ModelID: "partial"}]
			if !free.Valid() || free.CacheReadPer1K == nil || *free.CacheReadPer1K != 0 || free.CacheWritePer1K != nil {
				t.Fatalf("free rate = %+v", free)
			}
			if partial.InputPer1K == nil || partial.OutputPer1K != nil || partial.CacheReadPer1K != nil {
				t.Fatalf("partial rate = %+v", partial)
			}
		})
	}
}

func TestLiteLLMCacheLifetimeAndContextTiers(t *testing.T) {
	r, err := ParseLiteLLMRate([]byte(`{"input_cost_per_token":0.001,"output_cost_per_token":0.002,"cache_creation_input_token_cost_above_1hr":0.002,"input_cost_per_token_above_272k_tokens":0.003,"cache_creation_input_token_cost_above_1hr_above_272k_tokens":0.006}`))
	testutil.FailErr(t, "parse lifetime tiers", err)
	if *r.CacheWrite1HPer1K != 2 {
		t.Fatalf("base rate = %+v", r)
	}
	tier := r.ForPrompt(272001)
	if *tier.InputPer1K != 3 || *tier.CacheWrite1HPer1K != 6 || tier.CacheReadPer1K != nil {
		t.Fatalf("tier = %+v", tier)
	}
}

func TestFeedRetainsCacheWriteOnlyRate(t *testing.T) {
	table, err := ParseLitellm([]byte(`{"cache-only":{"litellm_provider":"openai","cache_creation_input_token_cost_above_1hr":0.002}}`))
	testutil.FailErr(t, "parse cache-write-only rate", err)
	rate, ok := table.Rates[RateKey{Kind: "openai", ModelID: "cache-only"}]
	if !ok || rate.CacheWrite1HPer1K == nil || *rate.CacheWrite1HPer1K != 2 || rate.InputPer1K != nil {
		t.Fatalf("cache-write-only rate = %+v, present=%v", rate, ok)
	}
}

func TestDiskCacheSeparatesPunctuationIDsAndVerifiesSourceID(t *testing.T) {
	dir := t.TempDir()
	if cachePath(dir, "a.b") == cachePath(dir, "a_b") {
		t.Fatalf("cachePath collided for a.b and a_b: %s", cachePath(dir, "a.b"))
	}

	priceA := 1.0
	priceB := 2.0
	tableA := RateTable{
		Status: StatusOK,
		Rates: map[RateKey]Rate{
			{Kind: "openai", ModelID: "m"}: {Currency: "USD", InputPer1K: &priceA},
		},
	}
	tableB := RateTable{
		Status: StatusOK,
		Rates: map[RateKey]Rate{
			{Kind: "openai", ModelID: "m"}: {Currency: "USD", InputPer1K: &priceB},
		},
	}
	testutil.FailErr(t, "write a.b", writeDiskCache(dir, "a.b", tableA))
	testutil.FailErr(t, "write a_b", writeDiskCache(dir, "a_b", tableB))

	gotA, okA, err := readDiskCache(dir, "a.b")
	testutil.FailErr(t, "read a.b", err)
	if !okA || gotA.Rates[RateKey{Kind: "openai", ModelID: "m"}].InputPer1K == nil || *gotA.Rates[RateKey{Kind: "openai", ModelID: "m"}].InputPer1K != 1.0 {
		t.Fatalf("read a.b = ok:%v rates:%+v, want 1.0", okA, gotA.Rates)
	}

	gotB, okB, err := readDiskCache(dir, "a_b")
	testutil.FailErr(t, "read a_b", err)
	if !okB || gotB.Rates[RateKey{Kind: "openai", ModelID: "m"}].InputPer1K == nil || *gotB.Rates[RateKey{Kind: "openai", ModelID: "m"}].InputPer1K != 2.0 {
		t.Fatalf("read a_b = ok:%v rates:%+v, want 2.0", okB, gotB.Rates)
	}

	// Tampering source_id inside the cached file must not satisfy a read for a.b.
	raw, err := os.ReadFile(cachePath(dir, "a.b"))
	testutil.FailErr(t, "read raw cache", err)
	var dc diskCache
	testutil.FailErr(t, "unmarshal cache", json.Unmarshal(raw, &dc))
	dc.SourceID = "other"
	tampered, err := json.Marshal(dc)
	testutil.FailErr(t, "marshal tampered cache", err)
	testutil.FailErr(t, "write tampered cache", os.WriteFile(cachePath(dir, "a.b"), tampered, 0o600))

	if _, ok, err := readDiskCache(dir, "a.b"); err != nil || ok {
		t.Fatalf("readDiskCache accepted mismatched source_id: ok=%v err=%v", ok, err)
	}
}
