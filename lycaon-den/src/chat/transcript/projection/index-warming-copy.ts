import { isIndexWarmingTier, isIndexWarmingTierSeeded } from "../../../api/vocab-groups.generated.ts";
import type { IndexWarmingMeta } from "../../../api/types.ts";

/** Index warming is visible only in verbose transcripts. */
export function shouldShowIndexWarmingInTranscript(verboseMode?: boolean): boolean {
  return verboseMode ?? false;
}

export const indexWarmingToolName = "Index prefetch";

export function indexWarmingTriggerPhrase(trigger: IndexWarmingMeta["trigger"]): string {
  switch (trigger) {
    case "declared_url":
      return "prefetch for shared link";
    case "search":
      return "after web_search";
    case "fetch":
      return "after fetch_url";
    case "search_seed":
    case "stack_warm":
    case "history_rewarm":
    case "starved_rewarm":
    case "bootstrap":
      return "background prefetch";
    default:
      trigger satisfies never;
      return "unknown prefetch trigger";
  }
}

export function indexWarmingTriggerDetail(trigger: IndexWarmingMeta["trigger"]): string {
  switch (trigger) {
    case "declared_url":
      return "Cached the explicitly shared link and nearby pages on your device.";
    case "search":
      return "Cached hosts from that web_search locally for faster follow-ups.";
    case "fetch":
      return "Cached the opened page's site locally.";
    case "search_seed":
    case "stack_warm":
    case "history_rewarm":
    case "starved_rewarm":
    case "bootstrap":
      return "Background work cached pages into your local web index.";
    default:
      trigger satisfies never;
      return "Index warming ran with an unrecognized trigger.";
  }
}

export function indexWarmingTopicNote(topic: string, trigger: IndexWarmingMeta["trigger"]): string {
  const trimmed = topic.trim();
  switch (trigger) {
    case "declared_url":
      return `Site cache for the shared link: "${trimmed}".`;
    case "search":
      return `Follow-up cache for web_search: "${trimmed}".`;
    case "fetch":
      return `Site cache around "${trimmed}".`;
    case "search_seed":
    case "stack_warm":
    case "history_rewarm":
    case "starved_rewarm":
    case "bootstrap":
      return trimmed;
    default:
      trigger satisfies never;
      return trimmed;
  }
}

export function indexWarmingTierDetail(tier?: IndexWarmingMeta["tier"]): string | null {
  if (tier === undefined || tier === "") return null;
  if (!isIndexWarmingTier(tier)) return "Unrecognized warming tier.";
  return isIndexWarmingTierSeeded(tier)
    ? "Also asked Summarizer for new publisher names to cache."
    : "Known and linked hosts only — no Summarizer seed.";
}

export function indexWarmingStatsLine(meta: IndexWarmingMeta): string | null {
  const hostN = meta.hosts?.length ?? 0;
  const pageN = meta.pages ?? 0;
  if (hostN === 0 && pageN === 0) return null;
  return `${hostN} host${hostN === 1 ? "" : "s"}, ${pageN} page${pageN === 1 ? "" : "s"}`;
}

/** Chicklet titles omit the topic. */
export function indexWarmingChickletTitle(meta: IndexWarmingMeta): string {
  const parts: string[] = [indexWarmingTriggerPhrase(meta.trigger)];
  const stats = indexWarmingStatsLine(meta);
  if (stats) parts.push(stats);
  if (parts.length === 1 && meta.skip_reason) return meta.skip_reason;
  return parts.join(" · ");
}

export function indexWarmingSkipNote(skipReason: string, kind: IndexWarmingMeta["skip_kind"]): string {
  switch (kind) {
    case "hourly_seed_cap":
      return "Summarizer seed skipped — hourly cap reached.";
    case "summarizer_unavailable":
      return "Summarizer seed skipped — no model configured.";
    case "interactive_search_active":
      return "Summarizer seed skipped — a live search was in progress.";
    case "discovery_busy":
      return "Skipped — another crawl held the discovery slot.";
    case "seed_failure":
    case undefined:
      return `Skipped — ${skipReason}.`;
    default:
      kind satisfies never;
      return `Skipped (unrecognized reason) — ${skipReason}.`;
  }
}
