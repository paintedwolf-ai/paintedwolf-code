package pricing

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/providerkind"
)

// KindForExternalSlug resolves a pricing source's provider name to a declared
// kind with a feed key: a feed key first, then a declared pricing dialect,
// then the kind's own name.
func KindForExternalSlug(slug string) (string, bool) {
	slug = strings.ToLower(strings.TrimSpace(slug))
	if slug == "" {
		return "", false
	}
	kinds, err := providerkind.Load()
	if err != nil {
		return "", false
	}
	if kind, ok := kinds.KindForFeedKey(slug); ok {
		return kind, true
	}
	if kind, ok := kinds.KindForPricingDialect(slug); ok {
		if spec, _ := kinds.Lookup(kind); spec.FeedKey != "" {
			return kind, true
		}
	}
	if spec, ok := kinds.Lookup(slug); ok && spec.FeedKey != "" {
		return slug, true
	}
	return "", false
}

// putHostRate indexes prices only for mapped provider kinds and canonical model IDs.
func putHostRate(rates map[RateKey]Rate, providerSlug, apiModelID string, rate Rate) {
	if strings.TrimSpace(apiModelID) == "" || !rateNonEmpty(rate) {
		return
	}
	kind, ok := KindForExternalSlug(providerSlug)
	if !ok {
		return
	}
	apiModelID = NormalizeRateModelID(kind, apiModelID)
	if apiModelID == "" {
		return
	}
	rates[RateKey{Kind: RateKind(kind), ModelID: apiModelID}] = rate
}

func rateNonEmpty(r Rate) bool {
	return r.InputPer1K != nil || r.OutputPer1K != nil || r.CacheReadPer1K != nil || r.CacheWritePer1K != nil || r.CacheWrite1HPer1K != nil
}

func validateRateTable(table RateTable) error {
	if len(table.Rates) == 0 {
		return fmt.Errorf("parsed zero rates")
	}
	for key, rate := range table.Rates {
		if strings.TrimSpace(key.Kind) == "" || strings.TrimSpace(key.ModelID) == "" {
			return fmt.Errorf("rate has empty identity")
		}
		if !strings.EqualFold(strings.TrimSpace(rate.Currency), "USD") {
			return fmt.Errorf("rate for %s/%s has unsupported currency %q", key.Kind, key.ModelID, rate.Currency)
		}
		if !rate.Valid() {
			return fmt.Errorf("rate for %s/%s is invalid or empty", key.Kind, key.ModelID)
		}
	}
	return nil
}

// stripProviderPrefix removes "{slug}/" from a composite feed model key when present.
func stripProviderPrefix(providerSlug, modelKey string) string {
	modelKey = strings.TrimSpace(modelKey)
	providerSlug = strings.TrimSpace(providerSlug)
	if providerSlug == "" || modelKey == "" {
		return modelKey
	}
	prefix := providerSlug + "/"
	if strings.HasPrefix(modelKey, prefix) {
		return strings.TrimPrefix(modelKey, prefix)
	}
	kind, ok := KindForExternalSlug(providerSlug)
	if !ok {
		return modelKey
	}
	spec, _ := providerkind.Lookup(kind)
	for _, name := range append([]string{spec.FeedKey}, spec.PricingDialects...) {
		if name == "" {
			continue
		}
		if id, ok := strings.CutPrefix(modelKey, name+"/"); ok {
			return id
		}
	}
	return modelKey
}
