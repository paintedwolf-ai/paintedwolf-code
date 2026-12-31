import { createSearchRefresh } from "../../search/search-refresh.ts";
import type { SearchHit, SearchResponse } from "../../api/types.ts";
import { LycaonApiError } from "../../api/http.ts";
import { isApiErrorCodeSearchQueryLint } from "../../api/vocab-groups.generated.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { parseGlobField, type SearchMatchPrefs } from "../../search/search-match-prefs.ts";
import { crossbarServerQuery, shouldRunCrossbarServerSearch } from "../../search/crossbar-model.ts";
import { type CrossbarMode } from "../../search/crossbar-modes.ts";

export const SEARCH_DEBOUNCE_MS = 280;

export type CrossbarHitsPage = {
  key: string;
  hits: SearchHit[];
  failed: boolean;
};

export const EMPTY_HITS_PAGE: CrossbarHitsPage = { key: "", hits: [], failed: false };

export function crossbarHitsRequestKey(
  query: string,
  mode: CrossbarMode,
  projectId: string | null | undefined,
  sessionId: string | null | undefined,
  prefs: SearchMatchPrefs,
): string {
  return JSON.stringify({
    query: query.trim(),
    mode,
    projectId: projectId?.trim() ?? "",
    sessionId: sessionId?.trim() ?? "",
    regex: prefs.regex,
    caseSensitive: prefs.caseSensitive,
    wholeWord: prefs.wholeWord,
    include: prefs.include,
    exclude: prefs.exclude,
  });
}

export type CrossbarRequestOptions = {
  open: () => boolean;
  originProjectId: () => string | null;
  originSessionId?: () => string | null | undefined;
  mode: () => CrossbarMode;
  hasLocalFileArm: () => boolean;
  activeSource: () => unknown;
  matchPrefs: () => SearchMatchPrefs;
  setHitsPage: (page: CrossbarHitsPage) => void;
  setSearchCoverage: (coverage: Pick<SearchResponse, "issues" | "exhaustive"> | null) => void;
  setSymbolRefreshStopped: (stopped: boolean) => void;
  setSearchErrorNote: (message: string) => void;
  setSearching: (busy: boolean) => void;
};

export function createCrossbarRequests({ open, originProjectId, originSessionId, mode, hasLocalFileArm,
  activeSource, matchPrefs, setHitsPage, setSearchCoverage, setSymbolRefreshStopped, setSearchErrorNote, setSearching,
}: CrossbarRequestOptions) {
  let debounceTimer: ReturnType<typeof setTimeout> | undefined;
  let searchGeneration = 0;
  let searchController: AbortController | undefined;
  const searchRefresh = createSearchRefresh();
  const runSearch = async (
    q: string,
    presentation: "foreground" | "background" = "foreground",
  ) => {
    if (!open()) return;
    searchController?.abort();
    const controller = new AbortController();
    searchController = controller;
    const generation = ++searchGeneration;
    const trimmed = q.trim();
    const currentMode = mode();
    const prefs = matchPrefs();
    const pid = originProjectId() ?? undefined;
    const sessionId = originSessionId?.()?.trim() || undefined;
    const requestKey = crossbarHitsRequestKey(trimmed, currentMode, pid, sessionId, prefs);
    if (activeSource()) {
      // The active source lane supplies both results and loading state.
      setHitsPage(EMPTY_HITS_PAGE);
      setSearchCoverage(null);
      setSearching(false);
      return;
    }
    if (!shouldRunCrossbarServerSearch(trimmed, currentMode, hasLocalFileArm())) {
      setHitsPage({ key: requestKey, hits: [], failed: false });
      setSearchCoverage(null);
      setSearchErrorNote("");
      setSearching(false);
      return;
    }
    const client = getLycaonClient();
    if (!client) {
      setHitsPage({ key: requestKey, hits: [], failed: true });
      setSearchCoverage(null);
      setSearching(false);
      return;
    }
    if (presentation === "foreground") setSearching(true);
    try {
      const result = await client.search(
        crossbarServerQuery(trimmed, currentMode),
        pid,
        {
          regex: prefs.regex,
          caseSensitive: prefs.caseSensitive,
          wholeWord: prefs.wholeWord,
          include: parseGlobField(prefs.include),
          exclude: parseGlobField(prefs.exclude),
          ...(sessionId ? { sessionId } : {}),
          budget: "interactive",
        },
        controller.signal,
      );
      if (generation !== searchGeneration) return;
      setHitsPage({ key: requestKey, hits: result.hits ?? [], failed: false });
      searchRefresh.schedule(result, () => {
        if (open() && generation === searchGeneration) {
          void runSearch(trimmed, "background");
        }
      });
      setSymbolRefreshStopped(searchRefresh.symbolExhausted());
      setSearchErrorNote("");
      setSearchCoverage(result);
    } catch (err) {
      if (generation !== searchGeneration) return;
      if (presentation === "background") {
        searchRefresh.clear();
        setSearchErrorNote("Results could not refresh. Type to search again.");
        return;
      }
      setHitsPage({ key: requestKey, hits: [], failed: true });
      // Keep rejected queries distinct from empty results.
      setSearchErrorNote(
        err instanceof LycaonApiError && isApiErrorCodeSearchQueryLint(err.code)
          ? err.message
          : "Search could not finish. Try again.",
      );
    } finally {
      if (generation === searchGeneration) {
        setSearching(false);
      }
    }
  };

  const scheduleSearch = (q: string) => {
    searchController?.abort();
    searchRefresh.reset();
    setSymbolRefreshStopped(false);
    if (debounceTimer) clearTimeout(debounceTimer);
    searchGeneration++;
    setSearchErrorNote("");
    setSearching(false);
    debounceTimer = setTimeout(() => void runSearch(q), SEARCH_DEBOUNCE_MS);
  };

  const cancelWhenClosed = () => {
      if (debounceTimer) {
        clearTimeout(debounceTimer);
        debounceTimer = undefined;
      }
      searchGeneration += 1;
      searchController?.abort();
      searchRefresh.clear();
  };
  const dispose = () => {
    searchGeneration++;
    searchController?.abort();
    searchRefresh.clear();
    if (debounceTimer) clearTimeout(debounceTimer);
  };
  return { runSearch, scheduleSearch, cancelWhenClosed, dispose };
}
