import type { CostSummary, TokenTotals } from "../api/types.ts";

export type CostRole = {
  id: "coordinator" | "workers" | "summarizer" | "cache_refresh";
  label: string;
  nano_usd: number;
  totals: TokenTotals;
};

export function sumTokens(totals: TokenTotals): number {
  return totals.prompt + totals.completion;
}

function hasBreakdownUsage(
  breakdown: CostSummary["cache_refresh"] | undefined,
): breakdown is NonNullable<CostSummary["cache_refresh"]> {
  if (!breakdown) return false;
  return (
    breakdown.estimated_nano_usd > 0 ||
    sumTokens(breakdown.token_totals) > 0 ||
    (breakdown.token_totals.cache_read ?? 0) > 0 ||
    (breakdown.token_totals.cache_write ?? 0) > 0
  );
}

export function costRoles(summary: CostSummary): CostRole[] {
  const roles: CostRole[] = [
    {
      id: "coordinator",
      label: "Coordinator",
      nano_usd: summary.coordinator.estimated_nano_usd,
      totals: summary.coordinator.token_totals,
    },
    {
      id: "workers",
      label: "Workers",
      nano_usd: summary.workers.estimated_nano_usd,
      totals: summary.workers.token_totals,
    },
    {
      id: "summarizer",
      label: "Summarizer",
      nano_usd: summary.summarizer.estimated_nano_usd,
      totals: summary.summarizer.token_totals,
    },
  ];
  if (hasBreakdownUsage(summary.cache_refresh)) {
    roles.push({
      id: "cache_refresh",
      label: "Cache refresh",
      nano_usd: summary.cache_refresh.estimated_nano_usd,
      totals: summary.cache_refresh.token_totals,
    });
  }
  return roles;
}
