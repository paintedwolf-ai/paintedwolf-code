import type { SearchResponse } from "../api/types.ts";
import { SEARCH_ISSUE_REASON } from "../api/vocab.generated.ts";

/** The file index is building or refreshing; its source_index events announce each new generation. */
function catalogWarming(result: Pick<SearchResponse, "issues">): boolean {
  return result.issues?.some((issue) =>
    issue.reason === SEARCH_ISSUE_REASON.CATALOG_WARMING ||
    issue.reason === SEARCH_ISSUE_REASON.CATALOG_INCOMPLETE ||
    issue.reason === SEARCH_ISSUE_REASON.CATALOG_REFRESHING,
  ) ?? false;
}

/** Indexing can fill missing generations and incomplete tree coverage. */
export function searchWarming(result: Pick<SearchResponse, "issues">): boolean {
  return catalogWarming(result) || (result.issues?.some((issue) => issue.reason === SEARCH_ISSUE_REASON.INDEX_WARMING) ?? false);
}

/** The interactive budget cut the answer short; the complete budget can extend it. */
export function searchNeedsRefinement(result: Pick<SearchResponse, "issues">): boolean {
  return result.issues?.some((issue) =>
    issue.reason === SEARCH_ISSUE_REASON.RESULT_LIMIT || issue.reason === SEARCH_ISSUE_REASON.TIME_BUDGET ||
    issue.reason === SEARCH_ISSUE_REASON.SYMBOL_PENDING || issue.reason === SEARCH_ISSUE_REASON.INDEX_WARMING,
  ) ?? false;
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
      issue.reason === SEARCH_ISSUE_REASON.INDEX_WARMING || issue.reason === SEARCH_ISSUE_REASON.SYMBOL_PENDING,
    ) ?? false);
  let timer: ReturnType<typeof setTimeout> | undefined;
  let attempt = 0;
  let symbolAttempts = 0;
  const clear = () => {
    if (timer !== undefined) clearTimeout(timer);
    timer = undefined;
  };
  const reset = () => { clear(); attempt = 0; symbolAttempts = 0; };
  const schedule = (result: Pick<SearchResponse, "issues">, rerun: () => void) => {
    clear();
    if (!searchCanAdvance(result)) { reset(); return; }
    const pendingSymbols = result.issues?.some((issue) => issue.reason === SEARCH_ISSUE_REASON.SYMBOL_PENDING) ?? false;
    if (pendingSymbols) {
      if (symbolAttempts >= 20) return;
      symbolAttempts++;
    }
    const delay = Math.min(750 * 2 ** attempt, 5000);
    attempt = Math.min(attempt + 1, 3);
    timer = setTimeout(() => { timer = undefined; rerun(); }, delay);
  };
  return { clear, reset, schedule };
}
