import { createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import type {
  ContributionSearchResult,
  ContributionSearchSource,
  SearchResponse,
  SourceIndexRootCoverage,
  SourceRevisionComparison,
  SourceSearchLocation,
  SourceSearchOutside,
} from "../../api/types.ts";
import { looksLikeRevisionSpec, resolveRevisionComparisons } from "../../files/review/revision-diffs.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { hostSharesDevice } from "../../platform/connection/host-identity.ts";
import { isTauriRuntime } from "../../platform/runtime.ts";
import {
  inventoryMru,
  orderIdleInventory,
  watchIndexedFiles,
  type InventoryFile,
} from "../../files/tree/file-inventory.ts";
import { projectFilesState } from "../../files/documents/files-buffer-state.ts";
import { activeProjectWorktreeIds, bufferCheckoutWorktreeId } from "../../files/source/files-checkout-scope.ts";
import { isOutsideRoot } from "../../files/source/outside-namespace.ts";
import { fetchCachedSourceSymbols } from "../../files/source/source-symbols-cache.ts";
import { recoverPickRefusal } from "../git/git-worktree-inspection.ts";
import { searchCoverageNote } from "../../search/search-status.ts";
import { createSourceSearchRefresh } from "../../search/source-search-refresh.ts";
import { type SearchMatchPrefs } from "../../search/search-match-prefs.ts";
import {
  crossbarArm,
  shouldRunCrossbarServerSearch,
  type CrossbarLineTarget,
  type CrossbarSymbolRow,
} from "../../search/crossbar-model.ts";
import type { CrossbarMode } from "../../search/crossbar-modes.ts";
import { contributionFrame } from "../../contributions/contribution-store.ts";
import {
  createCrossbarRequests,
  crossbarHitsRequestKey,
  EMPTY_HITS_PAGE,
  SEARCH_DEBOUNCE_MS,
  type CrossbarHitsPage,
} from "./crossbar-requests.ts";
import { sourceDisabledLabel } from "./CrossbarResults.tsx";
import { SOURCE_INDEX_STATE } from "../../api/vocab.generated.ts";

export type IndexPage = {
  query: string;
  files: InventoryFile[];
  location?: SourceSearchLocation;
  outside?: SourceSearchOutside;
};

export type CrossbarSymbolStatus = "idle" | "loading" | "ready" | "stale" | "unavailable";

export type CrossbarRevisions = {
  projectId: string;
  sessionId: string | undefined;
  query: string;
  comparisons: SourceRevisionComparison[];
};

export function sourcePrefixForQuery(rawQuery: string): string | undefined {
  return rawQuery
    .trimStart()
    .match(/^([a-z0-9]+(?:-[a-z0-9]+)*):/i)?.[1]
    ?.toLowerCase();
}

export function sourceQueryText(rawQuery: string): string {
  const raw = rawQuery.trimStart();
  const separator = raw.indexOf(":");
  return separator < 0 ? "" : raw.slice(separator + 1).trim();
}

type SourceResultsPage = {
  sourceId: string;
  query: string;
  frameRevision: string;
  results: ContributionSearchResult[];
};

const EMPTY_INDEX_PAGE: IndexPage = { query: "", files: [] };
const EMPTY_SOURCE_RESULTS: SourceResultsPage = { sourceId: "", query: "", frameRevision: "", results: [] };
const EMPTY_REVISIONS: CrossbarRevisions = {
  projectId: "",
  sessionId: undefined,
  query: "",
  comparisons: [],
};

export type UseCrossbarDataSourcesOptions = {
  open: () => boolean;
  originProjectId: () => string | null;
  originSessionId: () => string | null | undefined;
  query: () => string;
  mode: () => CrossbarMode;
  activeMode: () => CrossbarMode;
  matchPrefs: () => SearchMatchPrefs;
};

export function useCrossbarDataSources(options: UseCrossbarDataSourcesOptions) {
  const [hitsPage, setHitsPage] = createSignal<CrossbarHitsPage>(EMPTY_HITS_PAGE);
  const hits = () => hitsPage().hits;
  const [searching, setSearching] = createSignal(false);
  const [indexPage, setIndexPage] = createSignal<IndexPage>(EMPTY_INDEX_PAGE);
  const [indexing, setIndexing] = createSignal(false);
  const [indexError, setIndexError] = createSignal("");
  const [indexCoverage, setIndexCoverage] = createSignal<SourceIndexRootCoverage[]>([]);
  const [indexRevision, setIndexRevision] = createSignal(0);
  const [symbolRows, setSymbolRows] = createSignal<CrossbarSymbolRow[]>([]);
  const [symbolStatus, setSymbolStatus] = createSignal<CrossbarSymbolStatus>("idle");
  const [sourcePage, setSourcePage] = createSignal<SourceResultsPage>(EMPTY_SOURCE_RESULTS);
  const [sourcePending, setSourcePending] = createSignal(false);
  const [sourceError, setSourceError] = createSignal("");
  const sourceResults = () => sourcePage().results;
  const [searchErrorNote, setSearchErrorNote] = createSignal("");
  const [searchCoverage, setSearchCoverage] = createSignal<Pick<SearchResponse, "issues" | "exhaustive"> | null>(null);
  const [symbolRefreshStopped, setSymbolRefreshStopped] = createSignal(false);
  const [revisions, setRevisions] = createSignal<CrossbarRevisions>(EMPTY_REVISIONS);

  const searchBusy = () => searching() || indexing();
  const projectId = () => options.originProjectId()?.trim() ?? "";
  const sessionId = () => options.originSessionId()?.trim() || undefined;
  const hasLocalFileArm = () => projectId().length > 0;

  const searchSources = () => contributionFrame()?.search_sources ?? [];
  const activeSource = createMemo<ContributionSearchSource | null>(() => {
    // Accept auto-capitalized source prefixes.
    const prefix = sourcePrefixForQuery(options.query());
    return searchSources().find((source) => source.prefix === prefix) ?? null;
  });

  const activeSourceQuery = () => sourceQueryText(options.query());

  const sourceResultsMatch = (
    sourceId: string,
    queryText: string,
    frameRevision = contributionFrame()?.frame_revision ?? "",
  ): boolean => {
    const page = sourcePage();
    return (
      page.sourceId === sourceId &&
      page.query === queryText &&
      frameRevision.length > 0 &&
      page.frameRevision === frameRevision
    );
  };

  const sourceResultsCurrent = () => {
    const source = activeSource();
    if (!source) return true;
    return sourceResultsMatch(source.id, activeSourceQuery());
  };

  const currentHitsRequestKey = () =>
    crossbarHitsRequestKey(
      options.query(),
      options.mode(),
      options.originProjectId(),
      sessionId(),
      options.matchPrefs(),
    );

  const hitsResultsCurrent = () => {
    if (activeSource()) return true;
    if (!shouldRunCrossbarServerSearch(options.query().trim(), options.mode(), hasLocalFileArm())) {
      return true;
    }
    return hitsPage().key === currentHitsRequestKey();
  };

  const { runSearch, scheduleSearch, cancelWhenClosed, dispose: disposeSearchRequests } = createCrossbarRequests({
    open: options.open,
    originProjectId: options.originProjectId,
    originSessionId: sessionId,
    mode: options.mode,
    hasLocalFileArm,
    activeSource,
    matchPrefs: options.matchPrefs,
    setHitsPage,
    setSearchCoverage,
    setSymbolRefreshStopped,
    setSearchErrorNote,
    setSearching,
  });

  onCleanup(disposeSearchRequests);

  createSourceSearchRefresh(
    () => options.open() && !activeSource(),
    async () => {
      setIndexRevision((value) => value + 1);
      await runSearch(options.query(), "background");
    },
  );

  createEffect(projectId, () => {
    const query = untrack(() => options.open() ? options.query() : undefined, false);
    setRevisions(EMPTY_REVISIONS);
    if (query === undefined) return;
    setHitsPage(EMPTY_HITS_PAGE);
    setSearchCoverage(null);
    scheduleSearch(query);
  }, { defer: true });

  createEffect(() => {
    if (!options.open()) return;
    const source = activeSource();
    if (source) {
      return {
        source,
        sourceQuery: activeSourceQuery(),
        frameRevision: contributionFrame()?.frame_revision ?? "",
        pid: projectId(),
        client: getLycaonClient(),
      };
    }
  }, (request) => {
    if (!request) {
      setSourcePage(EMPTY_SOURCE_RESULTS);
      setSourcePending(false);
      setSourceError("");
      setSearching(false);
      return;
    }
    const { source, sourceQuery, pid, client } = request;
    if (!source.ready) {
      setSourcePage(EMPTY_SOURCE_RESULTS);
      setSourcePending(false);
      setSourceError(sourceDisabledLabel(source));
      setSearching(false);
      return;
    }
    if (!pid || !client || sourceQuery.length < source.min_query_length) {
      setSourcePage(EMPTY_SOURCE_RESULTS);
      setSourcePending(false);
      setSourceError("");
      setSearching(false);
      return;
    }
    const controller = new AbortController();
    setSourcePending(true);
    setSearching(false);
    setSourceError("");
    const timer = setTimeout(() => {
      const frame = contributionFrame();
      if (!frame) {
        setSourcePending(false);
        return;
      }
      setSearching(true);
      void client
        .searchContributionSource(
          pid,
          source.id,
          { frame_revision: frame.frame_revision, query: sourceQuery },
          controller.signal,
        )
        .then((response) => {
          if (!controller.signal.aborted) {
            setSourcePage({
              sourceId: source.id,
              query: sourceQuery,
              frameRevision: response.frame_revision || frame.frame_revision,
              results: response.results,
            });
          }
        })
        .catch((cause: unknown) => {
          if (!controller.signal.aborted) {
            setSourcePage({
              sourceId: source.id,
              query: sourceQuery,
              frameRevision: frame.frame_revision,
              results: [],
            });
            setSourceError(cause instanceof Error ? cause.message : String(cause));
          }
        })
        .finally(() => {
          if (!controller.signal.aborted) {
            setSourcePending(false);
            setSearching(false);
          }
        });
    }, SEARCH_DEBOUNCE_MS);
    return () => {
      clearTimeout(timer);
      controller.abort();
      setSourcePending(false);
    };
  });

  // The host ranks typed queries; only the idle list orders by local recency.
  const inventoryFiles = createMemo((): InventoryFile[] => {
    const pid = projectId();
    if (!pid) return [];
    const q = options.query().trim();
    const page = indexPage();
    if (crossbarArm(q).kind !== "search" || page.query !== q) return [];
    const entries = page.files;
    if (q) return entries;
    const buffers = projectFilesState(pid);
    const open = buffers.order.flatMap((key) => {
      const buffer = buffers.byKey[key];
      return buffer ? [{ rootId: buffer.rootId, path: buffer.path }] : [];
    });
    return orderIdleInventory(entries, { recent: inventoryMru(pid), open });
  });

  let inventoryQueryKey = "";
  let inventoryScopeKey = "";
  let inventoryHasResponse = false;
  const showsInventory = () =>
    projectId() &&
    !activeSource() &&
    crossbarArm(options.query()).kind === "search" &&
    (options.activeMode() === "everything" || options.activeMode() === "files");

  const coverageNote = () => {
    const errors = [searchErrorNote(), showsInventory() ? indexError() : ""].filter(Boolean);
    return (
      [...new Set(errors)].join(" ") ||
      searchCoverageNote(searchCoverage(), showsInventory() ? indexCoverage() : [], {
        symbolRefreshStopped: symbolRefreshStopped(),
      })
    );
  };

  createEffect(() => {
    if (!options.open() || activeSource()) return;
    const mode = options.activeMode();
    if (mode !== "everything" && mode !== "files") return;
    const pid = projectId();
    if (!pid) return null;
    indexRevision();
    return {
      pid,
      sourceQuery: options.query().trim(),
      sid: sessionId(),
      worktrees: activeProjectWorktreeIds(pid),
      client: getLycaonClient(),
    };
  }, (request) => {
    if (request === undefined) return;
    if (!request) {
      inventoryQueryKey = "";
      inventoryScopeKey = "";
      inventoryHasResponse = false;
      setIndexPage(EMPTY_INDEX_PAGE);
      setIndexError("");
      setIndexCoverage([]);
      return;
    }
    const { pid, sourceQuery, sid, worktrees, client } = request;
    const scopeKey = JSON.stringify([pid, sid, worktrees]);
    if (scopeKey !== inventoryScopeKey) {
      inventoryScopeKey = scopeKey;
      setIndexError("");
      setIndexCoverage([]);
    }
    const key = JSON.stringify([pid, sid, worktrees, sourceQuery]);
    if (key !== inventoryQueryKey) {
      inventoryQueryKey = key;
      inventoryHasResponse = false;
      setIndexPage(EMPTY_INDEX_PAGE);
    }
    if (crossbarArm(sourceQuery).kind !== "search") {
      setIndexPage(EMPTY_INDEX_PAGE);
      return;
    }
    if (!client) return;
    const controller = new AbortController();
    setIndexing(false);
    const timer = setTimeout(() => {
      if (!inventoryHasResponse) setIndexing(true);
      void recoverPickRefusal("read", { projectId: pid, worktreeIds: worktrees }, (wt) => watchIndexedFiles(
        client,
        pid,
        sourceQuery,
        (entries, page) => {
          if (controller.signal.aborted) return;
          inventoryHasResponse = true;
          setIndexPage({
            query: sourceQuery,
            files: [...entries],
            location: page.location,
            outside: page.outside,
          });
          setIndexCoverage(page.coverage);
          setIndexError(page.state === SOURCE_INDEX_STATE.FAILED ? "The file index could not be loaded. Try again." : "");
          setIndexing(false);
        },
        { sessionId: sid, ...(wt ? { worktreeId: wt } : {}), signal: controller.signal },
      ))
        .catch(() => {
          if (!controller.signal.aborted) {
            setIndexError("File results could not refresh. Type to search again.");
          }
        })
        .finally(() => {
          if (!controller.signal.aborted) setIndexing(false);
        });
    }, SEARCH_DEBOUNCE_MS);
    return () => {
      controller.abort();
      clearTimeout(timer);
      setIndexing(false);
    };
  });

  createEffect(() => {
    if (!options.open() || crossbarArm(options.query()).kind !== "file-symbols") return;
    const pid = projectId();
    if (!pid) return;
    const files = projectFilesState(pid);
    const key = files.activeKey;
    const buf = key ? files.byKey[key] : null;
    const client = getLycaonClient();
    if (!buf || buf.jobId || !client) return;
    const worktreeId = bufferCheckoutWorktreeId(pid, buf, activeProjectWorktreeIds(pid));
    const isOutside = isOutsideRoot(pid, buf.rootId);
    return { client, pid, sessionId: sessionId(), worktreeId, rootId: buf.rootId,
      isOutside, fileId: isOutside ? buf.fileId ?? undefined : undefined,
      path: buf.path, sha256: buf.baseSha256, bufferKey: buf.key };
  }, (request) => {
    if (!request) {
      setSymbolRows([]);
      setSymbolStatus("idle");
      return;
    }
    const { client, pid, sessionId, worktreeId, rootId, isOutside, fileId, path, sha256, bufferKey } = request;
    const controller = new AbortController();
    setSymbolRows([]);
    setSymbolStatus("loading");
    const timer = setTimeout(() => {
      void recoverPickRefusal("read", { projectId: pid, worktreeIds: worktreeId }, (wt) => fetchCachedSourceSymbols({
        client,
        projectId: pid,
        sessionId,
        ...(wt ? { worktreeId: wt } : {}),
        rootId,
        isOutside,
        fileId,
        path,
        sha256,
        signal: controller.signal,
      })).then((result) => {
        if (controller.signal.aborted) return;
        if (result.status === "stale") {
          setSymbolRows([]);
          setSymbolStatus("stale");
          return;
        }
        setSymbolRows(
          result.symbols.map((s) => ({
            name: s.name,
            kind: s.kind,
            line: s.line,
            rootId,
            path,
            bufferKey,
          })),
        );
        setSymbolStatus("ready");
      }).catch(() => {
        if (controller.signal.aborted) return;
        setSymbolRows([]);
        setSymbolStatus("unavailable");
      });
    }, SEARCH_DEBOUNCE_MS);
    return () => {
      clearTimeout(timer);
      controller.abort();
    };
  });

  // `:42` jumps within the file the editor shows.
  const lineTarget = createMemo((): CrossbarLineTarget | null => {
    const pid = projectId();
    if (!pid) return null;
    const files = projectFilesState(pid);
    const buf = files.activeKey ? files.byKey[files.activeKey] : null;
    if (!buf?.path) return null;
    return { rootId: buf.rootId, path: buf.path, ...(buf.jobId ? { jobId: buf.jobId } : {}) };
  });

  const canRevealOutside = () => isTauriRuntime() && hostSharesDevice();

  // A commit, branch, or range opens on the Diffs page; only host-resolved specs get a row.
  createEffect(() => {
    const q = options.query().trim();
    const pid = projectId();
    const client = getLycaonClient();
    if (
      !options.open() ||
      activeSource() ||
      !pid ||
      !client ||
      options.activeMode() !== "everything" ||
      crossbarArm(q).kind !== "search" ||
      !looksLikeRevisionSpec(q)
    ) {
      return;
    }
    return { q, pid, client, sid: sessionId() };
  }, (request) => {
    if (!request) {
      setRevisions(EMPTY_REVISIONS);
      return;
    }
    const { q, pid, client, sid } = request;
    const current = untrack(revisions, false);
    if (current.projectId !== pid || current.sessionId !== sid || current.query !== q) {
      setRevisions(EMPTY_REVISIONS);
    }
    const controller = new AbortController();
    const timer = setTimeout(
      () =>
        void (async () => {
          let comparisons: SourceRevisionComparison[] = [];
          try {
            comparisons = await resolveRevisionComparisons(client, pid, q, {
              sessionId: sid,
              signal: controller.signal,
            });
          } catch {
            // Not a revision here; other results still answer the query.
          }
          if (!controller.signal.aborted) {
            setRevisions({ projectId: pid, sessionId: sid, query: q, comparisons });
          }
        })(),
      SEARCH_DEBOUNCE_MS,
    );
    return () => {
      clearTimeout(timer);
      controller.abort();
    };
  });

  const resetSearchState = () => {
    setHitsPage(EMPTY_HITS_PAGE);
    setSearchErrorNote("");
    setSearchCoverage(null);
    setSearching(false);
    setSourcePage(EMPTY_SOURCE_RESULTS);
    setSourcePending(false);
    setRevisions(EMPTY_REVISIONS);
    setSymbolRows([]);
    setSymbolStatus("idle");
  };

  return {
    projectId,
    hits,
    hitsResultsCurrent,
    searchBusy,
    indexPage,
    symbolRows,
    symbolStatus,
    sourceResults,
    sourceResultsCurrent,
    sourceResultsMatch,
    sourcePending,
    sourceError,
    searchSources,
    activeSource,
    activeSourceQuery,
    inventoryFiles,
    coverageNote,
    lineTarget,
    canRevealOutside,
    revisions,
    scheduleSearch,
    cancelWhenClosed,
    setSearching,
    resetSearchState,
  };
}
