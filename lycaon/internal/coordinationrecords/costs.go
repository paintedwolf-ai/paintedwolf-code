package coordinationrecords

import (
	"context"
	"sort"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
)

func (d Deps) readCosts(ctx context.Context, req recordrelations.Request) ([]recordrelations.CostsRow, []recordrelations.Incomplete, error) {
	summary, err := d.Costs.Summary(ctx, api.CostScopeSession, d.effectiveRootSession(), d.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	filterPart, _ := req.Equal["part"].(string)
	rows := []recordrelations.CostsRow{
		totalCostRow(summary),
		breakdownCostRow("coordinator", summary.Coordinator, false),
		breakdownCostRow("workers", summary.Workers, true),
		breakdownCostRow("summarizer", summary.Summarizer, true),
	}
	if summary.CacheRefresh != nil {
		rows = append(rows, breakdownCostRow("cache_refresh", *summary.CacheRefresh, true))
	}
	if filterPart == "" {
		return rows, nil, nil
	}
	var out []recordrelations.CostsRow
	for _, r := range rows {
		if r.Part == filterPart {
			out = append(out, r)
		}
	}
	return out, nil, nil
}

func totalCostRow(s api.CostSummary) recordrelations.CostsRow {
	row := recordrelations.CostsRow{
		Part:                "total",
		EstimatedNanoUsd:    s.EstimatedNanoUsd,
		PromptTokens:        int64(s.TokenTotals.Prompt),
		CompletionTokens:    int64(s.TokenTotals.Completion),
		CacheReadTokens:     int64(s.TokenTotals.CacheRead),
		CacheWriteTokens:    int64(s.TokenTotals.CacheWrite),
		EstimateCoverage:    strPtr(string(s.EstimateCoverage)),
		UnpricedTokens:      int64Ptr(int64(s.UnpricedTokens)),
		UnknownCalls:        int64Ptr(int64(s.UnknownCalls)),
		UnknownChargedCalls: int64Ptr(int64(s.UnknownChargedCalls)),
		HostMeasuredTokens:  int64Ptr(int64(s.HostMeasuredTokens)),
	}
	if s.CacheSavings != nil {
		row.CacheSavingsNanoUsd = int64Ptr(s.CacheSavings.EstimatedNanoUsd)
		row.CacheUnpricedTokens = int64Ptr(int64(s.CacheSavings.UnpricedTokens))
	}
	return row
}

func breakdownCostRow(part string, b api.CostBreakdown, includeTaskCount bool) recordrelations.CostsRow {
	row := recordrelations.CostsRow{
		Part:             part,
		EstimatedNanoUsd: b.EstimatedNanoUsd,
		PromptTokens:     int64(b.TokenTotals.Prompt),
		CompletionTokens: int64(b.TokenTotals.Completion),
		CacheReadTokens:  int64(b.TokenTotals.CacheRead),
		CacheWriteTokens: int64(b.TokenTotals.CacheWrite),
	}
	if b.CacheSavings != nil {
		row.CacheSavingsNanoUsd = int64Ptr(b.CacheSavings.EstimatedNanoUsd)
		row.CacheUnpricedTokens = int64Ptr(int64(b.CacheSavings.UnpricedTokens))
	}
	if includeTaskCount {
		row.TaskCount = int64Ptr(int64(b.TaskCount))
	}
	return row
}

func (d Deps) readCostPricing(ctx context.Context, req recordrelations.Request) ([]recordrelations.CostPricingRow, []recordrelations.Incomplete, error) {
	summary, err := d.Costs.Summary(ctx, api.CostScopeSession, d.effectiveRootSession(), d.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	filterSource, _ := req.Equal["source"].(string)
	out := make([]recordrelations.CostPricingRow, 0, len(summary.PricingProvenance))
	for _, p := range summary.PricingProvenance {
		if filterSource != "" && p.Source != filterSource {
			continue
		}
		out = append(out, recordrelations.CostPricingRow{
			Source:   p.Source,
			PricedAt: formatRFC3339Ptr(p.PricedAt),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Source < out[j].Source })
	return out, nil, nil
}
