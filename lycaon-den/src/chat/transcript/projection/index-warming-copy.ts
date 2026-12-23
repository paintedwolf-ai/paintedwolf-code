import { INDEX_WARMING_SKIP_KIND, INDEX_WARMING_TRIGGER } from "../../../api/vocab.generated.ts";
import { isIndexWarmingTier, isIndexWarmingTierSeeded } from "../../../api/vocab-groups.generated.ts";
import type { IndexWarmingMeta } from "../../../api/types.ts";

/** Index warming is visible only in verbose transcripts. */
export function shouldShowIndexWarmingInTranscript(verboseMode?: boolean): boolean {
  return verboseMode ?? false;
}

export const indexWarmingToolName = "Index prefetch";

export function indexWarmingTriggerPhrase(trigger: IndexWarmingMeta["trigger"]): string {
  switch (trigger) {
    case INDEX_WARMING_TRIGGER.DECLARED_URL:
      return "prefetch for shared link";
    case INDEX_WARMING_TRIGGER.SEARCH:
      return "after web_search";
    case INDEX_WARMING_TRIGGER.FETCH:
      return "after fetch_url";
    case INDEX_WARMING_TRIGGER.SEARCH_SEED:
    case INDEX_WARMING_TRIGGER.STACK_WARM:
    case INDEX_WARMING_TRIGGER.HISTORY_REWARM:
    case INDEX_WARMING_TRIGGER.STARVED_REWARM:
    case INDEX_WARMING_TRIGGER.BOOTSTRAP:
      return "background prefetch";
    default:
      trigger satisfies never;
      return "unknown prefetch trigger";
  }
}

export function indexWarmingTriggerDetail(trigger: IndexWarmingMeta["trigger"]): string {
  switch (trigger) {
    case INDEX_WARMING_TRIGGER.DECLARED_URL:
      return "Cached the explicitly shared link and nearby pages on your device.";
    case INDEX_WARMING_TRIGGER.SEARCH:
      return "Cached hosts from that web_search locally for faster follow-ups.";
    case INDEX_WARMING_TRIGGER.FETCH:
      return "Cached the opened page's site locally.";
    case INDEX_WARMING_TRIGGER.SEARCH_SEED:
    case INDEX_WARMING_TRIGGER.STACK_WARM:
    case INDEX_WARMING_TRIGGER.HISTORY_REWARM:
    case INDEX_WARMING_TRIGGER.STARVED_REWARM:
    case INDEX_WARMING_TRIGGER.BOOTSTRAP:
      return "Background work cached pages into your local web index.";
    default:
      trigger satisfies never;
      return "Index warming ran with an unrecognized trigger.";
  }
}

export function indexWarmingTopicNote(topic: string, trigger: IndexWarmingMeta["trigger"]): string {
  const trimmed = topic.trim();
  switch (trigger) {
    case INDEX_WARMING_TRIGGER.DECLARED_URL:
      return `Site cache for the shared link: "${trimmed}".`;
    case INDEX_WARMING_TRIGGER.SEARCH:
      return `Follow-up cache for web_search: "${trimmed}".`;
    case INDEX_WARMING_TRIGGER.FETCH:
      return `Site cache around "${trimmed}".`;
    case INDEX_WARMING_TRIGGER.SEARCH_SEED:
    case INDEX_WARMING_TRIGGER.STACK_WARM:
    case INDEX_WARMING_TRIGGER.HISTORY_REWARM:
    case INDEX_WARMING_TRIGGER.STARVED_REWARM:
    case INDEX_WARMING_TRIGGER.BOOTSTRAP:
      return trimmed;
    default:
      trigger satisfies never;
      return trimmed;
  }
}

export function indexWarmingTierDetail(tier?: IndexWarmingMeta["tier"]): string | null {
  if (!tier) return null;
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
    case INDEX_WARMING_SKIP_KIND.HOURLY_SEED_CAP:
      return "Summarizer seed skipped — hourly cap reached.";
    case INDEX_WARMING_SKIP_KIND.SUMMARIZER_UNAVAILABLE:
      return "Summarizer seed skipped — no model configured.";
    case INDEX_WARMING_SKIP_KIND.INTERACTIVE_SEARCH_ACTIVE:
      return "Summarizer seed skipped — a live search was in progress.";
    case INDEX_WARMING_SKIP_KIND.DISCOVERY_BUSY:
      return "Skipped — another crawl held the discovery slot.";
    case INDEX_WARMING_SKIP_KIND.SEED_FAILURE:
    case undefined:
      return `Skipped — ${skipReason}.`;
    default:
      kind satisfies never;
      return `Skipped (unrecognized reason) — ${skipReason}.`;
  }
}
