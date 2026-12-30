import { createMemo, untrack, type Accessor } from "solid-js";
import { scrollportMotionForViewport } from "../../../platform/scrolling/scrollport-motion.ts";
import { TranscriptPageIntent } from "./transcript-page-intent.ts";
import {
  traceTranscriptPageApply,
  traceTranscriptPageRequest,
} from "./transcript-paging-trace.ts";
import type { LycaonClient } from "../../../api/client.ts";
import type { Message } from "../../../api/types.ts";
import type { AppStore } from "../../../store/app-state-model.ts";
import {
  subscribeStreamScroll,
} from "../../stream/stream-scroll.ts";
import type { TranscriptRevealAnchor } from "../presentation/transcript-reveal-target.ts";
import type { DisplayTranscriptItem } from "../projection/transcript-item-model.ts";
import { transcriptItemOrd } from "../projection/transcript-item-order.ts";
import {
  markAdmittedTranscriptReachSettled,
  publishAdmittedTranscriptReach,
  publishTranscriptReaderReach,
  releaseAdmittedTranscriptReach,
} from "../history/transcript-reader-reach.ts";
import {
  DEFAULT_TRANSCRIPT_ORD_DENSITY_PX,
  transcriptRunwayHeight,
  transcriptRunwayOrd,
  type TranscriptUnloadedOrds,
} from "../history/transcript-runway.ts";
import type { MeasuredTranscriptVirtualizer } from "./transcript-virtualizer.ts";
import {
  DEFAULT_TRANSCRIPT_PAGE_LIMIT,
  contiguousWindowRows,
  presentedOrdSpan,
  transcriptPageQuery,
  transcriptPageRequest,
  transcriptPageRequestKey,
  transcriptSeekRequest,
  unloadedTranscriptOrds,
  type TranscriptOrdSpan,
  type TranscriptPageEdge,
  type TranscriptPageRequest,
} from "./transcript-window.ts";

/** History loads while the reader is within this many viewports of a resident edge. */
export const LOAD_MORE_VIEWPORTS = 2;

/** Session-coordinate geometry for the presented resident window and unloaded runways. */
export type TranscriptHistoryGeometry = {
  /** Scroll offset where the first resident row begins (after the older runway). */
  residentStartPx: number;
  /** Scroll offset where the last resident row ends (before the newer runway). */
  residentEndPx: number;
  /** Height of the unloaded newer runway below the resident window, when known. */
  afterPx?: number;
  /** Measured pixels per message ordinal from the virtualizer's runway budget. */
  densityPxPerOrd?: number;
  /** Ordinal span of the presented resident window, when any rows are resident. */
  residentSpan: TranscriptOrdSpan | undefined;
  /** Unloaded ordinal counts on each side of the presented resident window. */
  unloaded: TranscriptUnloadedOrds;
  /** Freezes the runway side a scrollbar seek targets until the sought page lands. */
  prepareLanding: (targetPx: number) => void;
  /** Clears a prepared seek landing when loading fails or the jump is given up. */
  clearLanding?: () => void;
};

/** Session-coordinate history inputs and geometry for a chat transcript's virtualizer and paging. */
export function createTranscriptHistoryView(opts: {
  enabled: () => boolean;
  messages: () => readonly Message[];
  items: Accessor<readonly DisplayTranscriptItem[]>;
  appStore: () => AppStore | undefined;
}): {
  unloadedOrds: () => TranscriptUnloadedOrds;
  geometry: (virtualizer: MeasuredTranscriptVirtualizer) => TranscriptHistoryGeometry | null;
} {
  const storeGeometry = createMemo(() => {
    if (!opts.enabled()) return;
    const transcript = opts.appStore()?.state.transcript;
    if (!transcript) return;
    // Paging replaces the window; in-place row updates publish a revision.
    void transcript.revision;
    return untrack(() => ({
      span: presentedOrdSpan(transcript),
      unloaded: unloadedTranscriptOrds(transcript),
    }), false);
  });
  const residentOrdSpan = createMemo<TranscriptOrdSpan | undefined>(() => {
    if (!opts.enabled()) return;
    const measured = storeGeometry();
    if (measured) return measured.span;

    const ordById = new Map<string, number>();
    for (const msg of opts.messages()) {
      if (msg.ord != null && msg.ord > 0) ordById.set(msg.id, msg.ord);
    }
    let firstOrd = Infinity;
    let lastOrd = -Infinity;
    for (const item of opts.items()) {
      const ord = transcriptItemOrd(item, ordById);
      if (ord === undefined) continue;
      if (ord < firstOrd) firstOrd = ord;
      if (ord > lastOrd) lastOrd = ord;
    }
    return firstOrd <= lastOrd ? { firstOrd, lastOrd } : undefined;
  });
  const unloadedOrds = () => storeGeometry()?.unloaded ?? { before: 0, after: 0 };
  const geometry = (
    virtualizer: MeasuredTranscriptVirtualizer,
  ): TranscriptHistoryGeometry | null => {
    if (!opts.enabled()) return null;
    const extent = virtualizer.residentExtent();
    const runway =
      typeof virtualizer.runway === "function" ? virtualizer.runway() : undefined;
    return {
      residentStartPx: extent.startPx,
      residentEndPx: extent.endPx,
      ...(runway
        ? { afterPx: runway.afterPx, densityPxPerOrd: runway.densityPxPerOrd }
        : {}),
      residentSpan: residentOrdSpan(),
      unloaded: unloadedOrds(),
      prepareLanding: (targetPx) => virtualizer.prepareLanding(targetPx),
      clearLanding: () => virtualizer.clearLanding(),
    };
  };
  return { unloadedOrds, geometry };
}

async function fetchTranscriptRequest(
  client: LycaonClient,
  appStore: AppStore,
  sessionId: string,
  request: TranscriptPageRequest,
  opts?: { publishAdmittedReach?: boolean },
): Promise<boolean> {
  if (appStore.state.transcriptSessionId !== sessionId) return false;
  const epoch = appStore.state.sessionViewEpoch;
  const prevSpan = request.edge === "seek" ? presentedOrdSpan(appStore.state.transcript) : undefined;
  const page = await client.listSessionMessages(sessionId, {
    limit: DEFAULT_TRANSCRIPT_PAGE_LIMIT,
    ...transcriptPageQuery(request),
  });
  if (appStore.state.transcriptSessionId !== sessionId || appStore.state.sessionViewEpoch !== epoch) {
    traceTranscriptPageApply({
      request,
      messages: page.messages,
      applied: false,
      advanced: false,
      tw: appStore.state.transcript,
    });
    return false;
  }
  const applied = appStore.actions.loadTranscriptPage(request, page);
  const loaded = applied && page.messages.length > 0;
  if (opts?.publishAdmittedReach && loaded && request.edge !== "start") {
    let firstOrd = Infinity;
    let lastOrd = -Infinity;
    for (const msg of page.messages) {
      if (typeof msg.ord === "number" && Number.isFinite(msg.ord) && msg.ord > 0) {
        if (msg.ord < firstOrd) firstOrd = msg.ord;
        if (msg.ord > lastOrd) lastOrd = msg.ord;
      }
    }
    if (firstOrd <= lastOrd) {
      publishAdmittedTranscriptReach(sessionId, { firstOrd, lastOrd }, request.edge);
    }
  }
  let advanced = false;
  if (loaded) {
    if (request.edge === "seek") {
      const nextSpan = presentedOrdSpan(appStore.state.transcript);
      advanced = Boolean(
        nextSpan &&
          (!prevSpan ||
            nextSpan.firstOrd !== prevSpan.firstOrd ||
            nextSpan.lastOrd !== prevSpan.lastOrd),
      );
    } else {
      const next = transcriptPageRequest(appStore.state.transcript, request.edge);
      advanced = !next || transcriptPageRequestKey(next) !== transcriptPageRequestKey(request);
    }
  } else if (!applied && request.edge !== "seek" && request.edge !== "start") {
    // Another concurrent jump already applied this page and advanced the cursor.
    const next = transcriptPageRequest(appStore.state.transcript, request.edge);
    advanced = Boolean(
      next && transcriptPageRequestKey(next) !== transcriptPageRequestKey(request),
    );
  }
  traceTranscriptPageApply({
    request,
    messages: page.messages,
    applied,
    advanced,
    tw: appStore.state.transcript,
  });
  return advanced;
}

/** Fetches one page at a resident edge; returns true when the resident edge advanced. */
export async function loadTranscriptPage(
  client: LycaonClient,
  appStore: AppStore,
  sessionId: string,
  edge: Exclude<TranscriptPageEdge, "start">,
): Promise<boolean> {
  const request = transcriptPageRequest(appStore.state.transcript, edge);
  if (!request) return false;
  return fetchTranscriptRequest(client, appStore, sessionId, request);
}

/** True when the row containing an anchor is resident. */
export function revealAnchorResident(
  messages: readonly Message[],
  anchor: TranscriptRevealAnchor,
): boolean {
  const id = anchor.anchorId.trim();
  if (!id) return false;
  if (anchor.chicklet === "tool") {
    const hasCall = messages.some((msg) =>
      (msg.tool_calls ?? []).some((call) => (call.id ?? "").trim() === id),
    );
    if (hasCall) return true;
    const resultMsg = messages.find((msg) => (msg.tool_result?.tool_call_id ?? "").trim() === id);
    if (!resultMsg) return false;
    const parentId = resultMsg.tool_result?.assistant_message_id?.trim();
    return !parentId || messages.some((msg) => msg.id === parentId);
  }
  return messages.some((msg) => msg.id === id);
}

/** Load older pages until an anchor is resident or history is exhausted. */
export function ensureTranscriptRevealAnchorLoaded(
  client: LycaonClient,
  appStore: AppStore,
  sessionId: string,
  anchor: TranscriptRevealAnchor,
): Promise<boolean> {
  // Across a tail gap only presented rows count; the walk resets to reach the tail.
  return loadTranscriptHistoryUntil(client, appStore, sessionId, () =>
    revealAnchorResident(contiguousWindowRows(appStore.state.transcript), anchor),
  );
}

/** Load older pages until `resident` holds or history is exhausted. */
export async function loadTranscriptHistoryUntil(
  client: LycaonClient,
  appStore: AppStore,
  sessionId: string,
  resident: () => boolean,
): Promise<boolean> {
  const epoch = appStore.state.sessionViewEpoch;
  const current = () => appStore.state.transcriptSessionId === sessionId && appStore.state.sessionViewEpoch === epoch;
  if (!current()) return false;
  if (resident()) return true;
  // A tail gap requires a contiguous scan from the tail.
  if (appStore.state.transcript.hasTailGap) {
    appStore.actions.resetOlderTranscriptPages();
    if (resident()) return true;
  }
  while (current() && await loadTranscriptPage(client, appStore, sessionId, "older")) {
    if (!current()) return false;
    if (resident()) return true;
  }
  return current() && resident();
}

function ordInRunway(
  targetPx: number,
  layout: TranscriptHistoryGeometry,
  scrollHeightPx: number,
): number | undefined {
  const span = layout.residentSpan;
  if (!span) return undefined;
  const firstOrd = Math.max(1, span.firstOrd - layout.unloaded.before);
  const lastOrd = Math.max(span.lastOrd, span.lastOrd + layout.unloaded.after);
  const densityPxPerOrd =
    layout.densityPxPerOrd ?? DEFAULT_TRANSCRIPT_ORD_DENSITY_PX;
  const afterPx =
    layout.afterPx ??
    Math.max(
      0,
      scrollHeightPx - layout.residentEndPx,
      transcriptRunwayHeight(layout.unloaded.after, densityPxPerOrd),
    );
  return transcriptRunwayOrd({
    offsetPx: targetPx,
    originPx: 0,
    runway: {
      beforePx: layout.residentStartPx,
      afterPx,
      densityPxPerOrd,
    },
    residentHeightPx: Math.max(0, layout.residentEndPx - layout.residentStartPx),
    residentSpan: span,
    bounds: { firstOrd, lastOrd },
    unloaded: layout.unloaded,
  });
}

function readerReachOrds(
  layout: TranscriptHistoryGeometry | null,
  reachTopPx: number,
  reachBottomPx: number,
): TranscriptOrdSpan | undefined {
  if (!layout?.residentSpan) return undefined;
  const residentHeight = layout.residentEndPx - layout.residentStartPx;
  if (residentHeight <= 0) return layout.residentSpan;
  const { firstOrd, lastOrd } = layout.residentSpan;
  const ordSpan = Math.max(0, lastOrd - firstOrd);
  const topRatio = Math.min(
    1,
    Math.max(0, (reachTopPx - layout.residentStartPx) / residentHeight),
  );
  const bottomRatio = Math.min(
    1,
    Math.max(0, (reachBottomPx - layout.residentStartPx) / residentHeight),
  );
  const start = Math.round(firstOrd + topRatio * ordSpan);
  const end = Math.max(start, Math.round(firstOrd + bottomRatio * ordSpan));
  return { firstOrd: start, lastOrd: end };
}

/**
 * Load history while the reader nears a resident edge: older pages near the resident start,
 * newer pages across a tail gap near the resident end, and an ordinal seek when the reader
 * jumps into an unloaded session runway beyond the resident reach.
 */
export function createTranscriptPaging(
  streamTarget: HTMLElement,
  opts: {
    client: () => LycaonClient | undefined;
    appStore: AppStore;
    sessionId: () => string | undefined;
    geometry?: () => TranscriptHistoryGeometry | null;
    following?: () => boolean;
  },
): { dispose(): void; readerInput(direction: "up" | "down"): void } {
  let inFlight = false;
  let stopped = false;
  const intent = new TranscriptPageIntent();
  let settleFrame: number | undefined;
  let retryTimer: ReturnType<typeof setTimeout> | undefined;
  let previousOffset = streamTarget.scrollTop;
  const motion = scrollportMotionForViewport(streamTarget);

  const nextRequest = (): TranscriptPageRequest | undefined => {
    const top = streamTarget.scrollTop;
    const height = streamTarget.clientHeight;
    const bottom = top + height;
    const reach = height * LOAD_MORE_VIEWPORTS;
    const transcript = opts.appStore.state.transcript;
    const layout = opts.geometry?.() ?? null;
    const sessionId = opts.sessionId()?.trim();
    if (sessionId) {
      publishTranscriptReaderReach(
        sessionId,
        readerReachOrds(layout, top - reach, bottom + reach),
      );
      const dir = intent.currentDirection();
      opts.appStore.actions.trimTranscriptPages(
        dir === "older" ? "newer" : dir === "newer" ? "older" : undefined,
      );
    }
    if (layout) {
      const inBeforeRunway = !opts.following?.() && bottom < layout.residentStartPx - reach;
      const inAfterRunway = top > layout.residentEndPx + reach;
      if (inBeforeRunway || inAfterRunway) {
        const ord = ordInRunway(top, layout, streamTarget.scrollHeight);
        if (ord !== undefined) {
          intent.noteSeek(inBeforeRunway ? "older" : "newer");
          return transcriptSeekRequest(transcript, ord);
        }
      }
      const toOlder = top - layout.residentStartPx;
      const toNewer = layout.residentEndPx - bottom;
      const edge = intent.edge(
        transcript.hasMoreBefore && toOlder <= reach,
        transcript.hasTailGap && toNewer <= reach,
      );
      return edge ? transcriptPageRequest(transcript, edge) : undefined;
    }
    const belowReader = streamTarget.scrollHeight - top - height;
    const edge = intent.edge(
      transcript.hasMoreBefore && top <= reach,
      transcript.hasTailGap && belowReader <= reach,
    );
    return edge ? transcriptPageRequest(transcript, edge) : undefined;
  };

  const maybeLoad = () => {
    if (stopped || inFlight) return;
    const sessionId = opts.sessionId()?.trim();
    const client = opts.client();
    if (!sessionId || !client) return;
    const request = nextRequest();
    if (!request) return;
    const key = transcriptPageRequestKey(request);
    const delay = intent.retryDelay(key, performance.now());
    if (delay === undefined) return;
    if (delay > 0) {
      retryTimer ??= setTimeout(() => { retryTimer = undefined; maybeLoad(); }, delay);
      return;
    }
    const preparedLanding = request.edge === "seek";
    if (preparedLanding) {
      opts.geometry?.()?.prepareLanding(streamTarget.scrollTop);
    } else {
      opts.geometry?.()?.clearLanding?.();
    }
    traceTranscriptPageRequest({
      tw: opts.appStore.state.transcript,
      request,
      intent: intent.currentDirection(),
      scrollTop: streamTarget.scrollTop,
      scrollHeight: streamTarget.scrollHeight,
      layout: opts.geometry?.() ?? null,
    });
    inFlight = true;
    intent.started();
    let advanced = false;
    void fetchTranscriptRequest(client, opts.appStore, sessionId, request, {
      publishAdmittedReach: true,
    })
      .then((added) => {
        if (!added) {
          if (preparedLanding && !stopped) opts.geometry?.()?.clearLanding?.();
          intent.failed(key, performance.now());
          return;
        }
        advanced = true;
        intent.advanced();
        if (stopped) return;
        // Continue after the reading anchor settles.
        settleFrame = requestAnimationFrame(() => {
          maybeLoad();
          markAdmittedTranscriptReachSettled(sessionId);
        });
      })
      .catch(() => {
        if (preparedLanding && !stopped) opts.geometry?.()?.clearLanding?.();
        intent.failed(key, performance.now());
      })
      .finally(() => {
        inFlight = false;
        if (!advanced) maybeLoad();
      });
  };

  const noteReaderMovement = (edge: "older" | "newer") => {
    intent.noteInput(edge);
    const sessionId = opts.sessionId()?.trim();
    if (sessionId) releaseAdmittedTranscriptReach(sessionId, edge);
  };

  const stopCommits = motion?.subscribeCommits((source, position) => {
    if ((source === "thumb_drag" || source === "track_click") && position.top !== previousOffset) {
      noteReaderMovement(position.top < previousOffset ? "older" : "newer");
      maybeLoad();
    }
    previousOffset = position.top;
  });
  const unsubscribe = subscribeStreamScroll(streamTarget, () => {
    const offset = streamTarget.scrollTop;
    if (motion?.input.isDirectInputActive() && Math.abs(offset - previousOffset) > 1) {
      noteReaderMovement(offset < previousOffset ? "older" : "newer");
    }
    previousOffset = offset;
    maybeLoad();
  });
  queueMicrotask(maybeLoad);
  return {
    readerInput: (direction) => {
      noteReaderMovement(direction === "up" ? "older" : "newer");
      maybeLoad();
    },
    dispose: () => {
      stopped = true;
      opts.geometry?.()?.clearLanding?.();
      const sessionId = opts.sessionId()?.trim();
      if (sessionId) publishTranscriptReaderReach(sessionId, undefined);
      unsubscribe();
      stopCommits?.();
      if (retryTimer !== undefined) clearTimeout(retryTimer);
      if (settleFrame !== undefined) cancelAnimationFrame(settleFrame);
    },
  };
}
