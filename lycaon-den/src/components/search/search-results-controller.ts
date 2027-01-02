import { searchHitKey } from "./SearchResultGroup.tsx";
import { createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import type { SearchHit, SearchResponse } from "../../api/types.ts";
import type { SearchMatchOptions } from "../../api/http-capabilities/search.ts";
import { LycaonApiError } from "../../api/http.ts";
import { isApiErrorCodeSearchQueryLint } from "../../api/vocab-groups.generated.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { scrollportMotionForViewport } from "../../platform/scrolling/scrollport-motion.ts";
import { lintSearchQuery, lintFromApiError, type QueryLintError } from "../../search/search-query-model.ts";
import { recordRecentQuery } from "../../search/search-history.ts";
import { createSourceSearchRefresh } from "../../search/source-search-refresh.ts";
import { createSearchRefresh, searchNeedsRefinement, searchWarming } from "../../search/search-refresh.ts";
import { createPresentationWaiting } from "../../ui/presentation.ts";
import { createDebounced } from "../../ui/debounced.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";

type Options = {
  originProjectId: () => string | null;
  originSessionId?: () => string | null | undefined;
  residentLive: () => boolean;
  query: () => string;
  matchOptions: () => SearchMatchOptions;
  stopPreview: () => void;
  setPreviewLint: (value: QueryLintError | null) => void;
  clearReplace: () => void;
  updateRecent: () => void;
  reportError: (error: unknown) => void;
  replaceMode: () => boolean;
  previewCurrent: () => boolean;
  runReplacePreview: () => unknown;
};

type SearchPage = {
  response: SearchResponse;
  start: number;
};

export function createSearchResultsController(options: Options) {
  const [searchFrame, setSearchFrame] = createSignal<{
    pages: SearchPage[];
    index: number;
    scope?: { query: string; projectId?: string; options: SearchMatchOptions; budget: "interactive" | "complete" };
  }>({ pages: [], index: 0 });
  const searchPages = () => searchFrame().pages;
  const pageIndex = () => searchFrame().index;
  const currentPage = () => searchPages()[pageIndex()] ?? null;
  const response = () => currentPage()?.response ?? null;
  const indexing = () => { const result = response(); return result ? searchWarming(result) : false; };
  const [loading, setLoading] = createSignal(false);
  const [refining, setRefining] = createSignal(false);
  const [loadingPage, setLoadingPage] = createSignal(false);
  const [pageLoadFailed, setPageLoadFailed] = createSignal(false);
  const [searchFailed, setSearchFailed] = createSignal(false);
  const [symbolRefreshStopped, setSymbolRefreshStopped] = createSignal(false);
  const [apiLint, setApiLint] = createSignal<QueryLintError | null>(null);
  const [selectedHit, setSelectedHit] = createSignal<SearchHit | null>(null);
  const [selectedHitKey, setSelectedHitKey] = createSignal<string | null>(null);

  let searchGeneration = 0;
  let pageLoadGeneration: number | undefined;
  let searchController: AbortController | undefined;
  const searchRefresh = createSearchRefresh({ retryCatalog: false });
  let foregroundSearchGeneration: number | null = null;
  onCleanup(() => { searchGeneration++; options.stopPreview(); searchController?.abort(); searchRefresh.clear(); });
  const runSearch = async (
    q: string,
    presentation: "foreground" | "background" = "foreground",
  ) => {
    if (!options.residentLive()) return;
    if (presentation === "foreground") {
      scheduleSearch.cancel();
      searchRefresh.reset();
      setSymbolRefreshStopped(false);
    }
    searchController?.abort();
    const controller = new AbortController();
    searchController = controller;
    const generation = ++searchGeneration;
    setRefining(presentation === "background");
    setLoadingPage(false);
    const current = () => generation === searchGeneration;
    const trimmed = q.trim();
    if (!trimmed) {
      setRefining(false);
      foregroundSearchGeneration = null;
      setLoading(false);
      setLoadingPage(false);
      setPageLoadFailed(false);
      setSearchFailed(false);
      setSymbolRefreshStopped(false);
      setSearchFrame({ pages: [], index: 0 });
      setApiLint(null);
      options.setPreviewLint(null);
      setSelectedHit(null);
      setSelectedHitKey(null);
      options.clearReplace();
      return;
    }
    // Local lint is advisory.
    const optimistic = lintSearchQuery(trimmed);
    setApiLint(optimistic);
    const client = getLycaonClient();
    if (!client) {
      setRefining(false);
      foregroundSearchGeneration = null;
      setLoading(false);
      return;
    }
    if (presentation === "foreground") {
      foregroundSearchGeneration = generation;
      setSearchFailed(false);
      setLoading(true);
    }
    try {
      const match = options.matchOptions();
      const projectId = options.originProjectId() ?? undefined;
      const sessionId = options.originSessionId?.()?.trim() || undefined;
      const scopedMatch = sessionId ? { ...match, sessionId } : match;
      const budget = presentation === "foreground" ? "interactive" : "complete";
      const result = await client.search(
        trimmed,
        projectId,
        { ...scopedMatch, budget },
        controller.signal,
      );
      if (!current()) return;
      setSearchFrame({
        pages: [{ response: result, start: 0 }],
        index: 0,
        scope: { query: trimmed, projectId, options: scopedMatch, budget },
      });
      setPageLoadFailed(false);
      setSearchFailed(false);
      setApiLint(null);
      if (presentation === "foreground") {
        setSelectedHit(null);
        setSelectedHitKey(null);
      } else if (selectedHitKey()) {
        const selected = result.hits.find(
          (hit) => searchHitKey(hit) === selectedHitKey(),
        );
        setSelectedHit(selected ?? null);
        if (!selected) setSelectedHitKey(null);
      }
      if (presentation === "foreground") {
        try {
          recordRecentQuery(trimmed, options.originProjectId());
          options.updateRecent();
        } catch {
          // History persistence failures must not discard usable search results.
        }
      }
      if (presentation === "foreground" && searchNeedsRefinement(result)) {
        setSymbolRefreshStopped(false);
        queueMicrotask(() => {
          if (options.residentLive() && current()) void runSearch(trimmed, "background");
        });
      } else {
        searchRefresh.schedule(result, () =>
          options.residentLive() && current() && void runSearch(trimmed, "background"),
        );
        setSymbolRefreshStopped(searchRefresh.symbolExhausted());
      }
    } catch (err) {
      if (!current()) return;
      if (presentation === "background") {
        searchRefresh.clear();
        setSearchFailed(true);
        options.reportError(err);
        return;
      }
      // Failed queries clear retained results and prior selection.
      setSearchFrame({ pages: [], index: 0 });
      setSelectedHit(null);
      setSelectedHitKey(null);
      if (err instanceof LycaonApiError && isApiErrorCodeSearchQueryLint(err.code)) {
        setApiLint(lintFromApiError(err));
      } else {
        setSearchFailed(true);
        options.reportError(err);
      }
    } finally {
      if (current()) setRefining(false);
      if (foregroundSearchGeneration === generation) {
        foregroundSearchGeneration = null;
        setLoading(false);
      }
    }
  };

  createSourceSearchRefresh(
    () => options.residentLive() && !options.replaceMode() && !!options.query().trim(),
    () => runSearch(options.query(), "background"),
    { revalidateOnReturn: false },
  );

  let resultsViewport: HTMLDivElement | undefined;
  const scrollCurrentPageToTop = () => {
    queueMicrotask(() => {
      const motion = resultsViewport ? scrollportMotionForViewport(resultsViewport) : undefined;
      motion?.cancelApplicationMotion();
      motion?.commit(0, "jump");
    });
  };

  const pageEnd = () => (currentPage()?.start ?? 0) + (response()?.hits.length ?? 0);
  const showPage = (index: number) => {
    if (!searchPages()[index]) return false;
    setSearchFrame((frame) => ({ ...frame, index }));
    setSelectedHit(null);
    setSelectedHitKey(null);
    setPageLoadFailed(false);
    scrollCurrentPageToTop();
    return true;
  };

  const loadNextPage = async (): Promise<boolean> => {
    const nextIndex = pageIndex() + 1;
    if (searchPages()[nextIndex]) return showPage(nextIndex);
    const start = pageEnd();
    const cursor = response()?.next_cursor?.trim();
    const client = getLycaonClient();
    const scope = searchFrame().scope;
    const generation = searchGeneration;
    if (!cursor || !client || !scope || foregroundSearchGeneration !== null || pageLoadGeneration === generation) return false;
    pageLoadGeneration = generation;
    setPageLoadFailed(false);
    setLoadingPage(true);
    try {
      const page = await client.search(
        scope.query,
        scope.projectId,
        { ...scope.options, budget: scope.budget, cursor },
        searchController?.signal,
      );
      if (generation !== searchGeneration) return false;
      setSearchFrame((frame) => ({ ...frame, index: nextIndex,
        pages: [...frame.pages.slice(0, nextIndex), { response: page, start }] }));
      setSelectedHit(null);
      setSelectedHitKey(null);
      scrollCurrentPageToTop();
      return true;
    } catch (err) {
      if (
        generation === searchGeneration &&
        err instanceof LycaonApiError &&
        err.code === API_ERROR_CODE.CURSOR_GENERATION_EXPIRED
      ) {
        setLoadingPage(false);
        await runSearch(options.query());
        return false;
      }
      if (generation === searchGeneration) {
        setPageLoadFailed(true);
        options.reportError(err);
      }
      return false;
    } finally {
      if (pageLoadGeneration === generation) pageLoadGeneration = undefined;
      if (generation === searchGeneration) setLoadingPage(false);
    }
  };

  createEffect(options.residentLive, (live) => {
    if (!live) {
      options.stopPreview();
      searchRefresh.clear();
      searchGeneration++;
      searchController?.abort();
      foregroundSearchGeneration = null;
      setLoading(false);
      setRefining(false);
      setLoadingPage(false);
      return;
    }
    untrack(() => {
      if (options.replaceMode() && !options.previewCurrent()) void options.runReplacePreview();
      // Index events missed while hidden: one request revalidates the view.
      const requestChanged = searchRequestChanged();
      if (requestChanged || (!options.replaceMode() && options.query().trim())) {
        void runSearch(options.query(), requestChanged ? "foreground" : "background");
      }
    }, false);
  }, { defer: true });

  const scheduleSearch = createDebounced(() => void runSearch(options.query()));
  const scopedMatchOptions = () => {
    const match = options.matchOptions();
    const sessionId = options.originSessionId?.()?.trim() || undefined;
    return sessionId ? { ...match, sessionId } : match;
  };
  // Debounce only material request changes.
  const searchRequestKey = createMemo(() =>
    JSON.stringify({
      query: options.query(),
      projectId: options.originProjectId() ?? undefined,
      options: scopedMatchOptions(),
    }),
  );
  const presentedSearchKey = () => {
    const scope = searchFrame().scope;
    return scope
      ? JSON.stringify({
          query: scope.query,
          projectId: scope.projectId,
          options: scope.options,
        })
      : null;
  };
  const searchRequestChanged = () =>
    Boolean(
      options.query().trim() &&
      !apiLint() &&
      !searchFailed() &&
      searchRequestKey() !== presentedSearchKey(),
    );
  const coldSearchPending = () =>
    loading() && response() == null;
  const retainingResults = () =>
    loading() && response() != null;
  const showRetainedWait = createPresentationWaiting(retainingResults);
  let lastScheduledSearchKey: string | undefined;
  createEffect(searchRequestKey, (key) => {
    if (key === lastScheduledSearchKey) return;
    lastScheduledSearchKey = key;
    searchGeneration++;
    searchController?.abort();
    foregroundSearchGeneration = null;
    setLoading(false);
    setRefining(false);
    setSearchFailed(false);
    searchRefresh.reset();
    setSymbolRefreshStopped(false);
    scheduleSearch();
  });

  const continueSymbolSearch = () => {
    const trimmed = options.query().trim();
    if (!trimmed) return;
    searchRefresh.reset();
    setSymbolRefreshStopped(false);
    void runSearch(trimmed, "background");
  };

  return { searchFrame, searchPages, pageIndex, currentPage, response, indexing,
    loading, refining, loadingPage, pageLoadFailed, searchFailed, symbolRefreshStopped,
    continueSymbolSearch, apiLint, setApiLint,
    selectedHit, setSelectedHit, selectedHitKey, setSelectedHitKey, runSearch,
    showPage, loadNextPage, searchRequestChanged, coldSearchPending, retainingResults,
    showRetainedWait, setResultsViewport: (el: HTMLDivElement) => { resultsViewport = el; },
    resultsViewport: () => resultsViewport,
  };
}

export type SearchResultsController = ReturnType<typeof createSearchResultsController>;
