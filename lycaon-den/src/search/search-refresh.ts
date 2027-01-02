import type { SearchIssueReason, SearchResponse } from "../api/types.ts";
import { SEARCH_ISSUE_REASON } from "../api/vocab.generated.ts";

const SEARCH_ISSUE_REASON_META = {
  result_limit: { catalogWarming: false, indexWarming: false, needsRefinement: true, canAdvance: false },
  executor_error: { catalogWarming: false, indexWarming: false, needsRefinement: false, canAdvance: false },
  files_skipped: { catalogWarming: false, indexWarming: false, needsRefinement: false, canAdvance: false },
  time_budget: { catalogWarming: false, indexWarming: false, needsRefinement: true, canAdvance: false },
  catalog_warming: { catalogWarming: true, indexWarming: false, needsRefinement: false, canAdvance: false },
  catalog_incomplete: { catalogWarming: true, indexWarming: false, needsRefinement: false, canAdvance: false },
  catalog_bounded: { catalogWarming: false, indexWarming: false, needsRefinement: false, canAdvance: false },
  catalog_failed: { catalogWarming: false, indexWarming: false, needsRefinement: false, canAdvance: false },
  catalog_refresh_failed: { catalogWarming: false, indexWarming: false, needsRefinement: false, canAdvance: false },
  catalog_refreshing: { catalogWarming: true, indexWarming: false, needsRefinement: false, canAdvance: false },
  index_warming: { catalogWarming: false, indexWarming: true, needsRefinement: true, canAdvance: true },
  symbol_pending: { catalogWarming: false, indexWarming: false, needsRefinement: true, canAdvance: true },
  symbol_budget: { catalogWarming: false, indexWarming: false, needsRefinement: false, canAdvance: false },
  watch_unproven: { catalogWarming: false, indexWarming: false, needsRefinement: false, canAdvance: false },
} as const satisfies Record<
  SearchIssueReason,
  { catalogWarming: boolean; indexWarming: boolean; needsRefinement: boolean; canAdvance: boolean }
>;

/** The file index is building or refreshing; its source_index events announce each new generation. */
function catalogWarming(result: Pick<SearchResponse, "issues">): boolean {
  return result.issues?.some((issue) => SEARCH_ISSUE_REASON_META[issue.reason].catalogWarming) ?? false;
}

/** Indexing can fill missing generations and incomplete tree coverage. */
export function searchWarming(result: Pick<SearchResponse, "issues">): boolean {
  return catalogWarming(result) || (result.issues?.some((issue) => SEARCH_ISSUE_REASON_META[issue.reason].indexWarming) ?? false);
}

/** The interactive budget cut the answer short; the complete budget can extend it. */
export function searchNeedsRefinement(result: Pick<SearchResponse, "issues">): boolean {
  return result.issues?.some((issue) => SEARCH_ISSUE_REASON_META[issue.reason].needsRefinement) ?? false;
}

type RefreshOptions = {
  /** False when source_index events refresh the surface instead. */
  retryCatalog?: boolean;
};

/** Retries one visible query while work can advance. */
export function createSearchRefresh({ retryCatalog = true }: RefreshOptions = {}) {
  // Pending symbols retain a frontier and can advance without background indexing.
  const searchCanAdvance = (result: Pick<SearchResponse, "issues">) =>
    (retryCatalog && catalogWarming(result)) || (result.issues?.some((issue) =>
      SEARCH_ISSUE_REASON_META[issue.reason].canAdvance,
    ) ?? false);
  let timer: ReturnType<typeof setTimeout> | undefined;
  let attempt = 0;
  let symbolAttempts = 0;
  let symbolRetryExhausted = false;
  const clear = () => {
    if (timer !== undefined) clearTimeout(timer);
    timer = undefined;
  };
  const reset = () => { clear(); attempt = 0; symbolAttempts = 0; symbolRetryExhausted = false; };
  const schedule = (result: Pick<SearchResponse, "issues">, rerun: () => void) => {
    clear();
    if (!searchCanAdvance(result)) { reset(); return; }
    const pendingSymbols = result.issues?.some((issue) => issue.reason === SEARCH_ISSUE_REASON.SYMBOL_PENDING) ?? false;
    if (pendingSymbols) {
      if (symbolAttempts >= 20) {
        symbolRetryExhausted = true;
        return;
      }
      symbolAttempts++;
    }
    symbolRetryExhausted = false;
    const delay = Math.min(750 * 2 ** attempt, 5000);
    attempt = Math.min(attempt + 1, 3);
    timer = setTimeout(() => { timer = undefined; rerun(); }, delay);
  };
  return { clear, reset, schedule, symbolExhausted: () => symbolRetryExhausted };
}
