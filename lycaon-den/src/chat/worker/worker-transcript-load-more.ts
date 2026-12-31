import type { LycaonClient } from "../../api/client.ts";
import type { WorkerTask } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { observeScrollportOffset } from "../../platform/scrolling/scrollport-offset.ts";
import { cancelScrollportFrame, scheduleScrollportFrame } from "../../platform/scrolling/scrollport-frame.ts";
import { LOAD_MORE_VIEWPORTS, revealAnchorResident } from "../transcript/layout/transcript-load-more.ts";
import type { TranscriptRevealAnchor } from "../transcript/presentation/transcript-reveal-target.ts";
import {
  DEFAULT_TRANSCRIPT_PAGE_LIMIT,
  contiguousWindowRows,
  transcriptPageQuery,
  transcriptPageRequest,
  transcriptPageRequestKey,
  type TranscriptPageEdge,
  type TranscriptWindow,
} from "../transcript/layout/transcript-window.ts";
import { workerTranscriptKey } from "./worker-transcript.ts";

/** Fetch one page at an edge of the worker's child session; false when that edge did not move. */
export async function loadWorkerTranscriptPage(
  client: LycaonClient,
  appStore: AppStore,
  worker: WorkerTask,
  edge: TranscriptPageEdge,
): Promise<boolean> {
  const sessionId = workerTranscriptKey(worker);
  const entry = sessionId ? appStore.state.workerTranscripts[sessionId] : undefined;
  const request = entry ? transcriptPageRequest(entry.window, edge) : undefined;
  if (!sessionId || !request) return false;
  const page = await client.listSessionMessages(sessionId, {
    limit: DEFAULT_TRANSCRIPT_PAGE_LIMIT,
    ...transcriptPageQuery(request),
  });
  if (appStore.actions.loadWorkerTranscriptPage(sessionId, request, page)) return true;
  // Another load, such as the reader's scrolling, may have moved this edge meanwhile.
  const window = appStore.state.workerTranscripts[sessionId]?.window;
  const next = window && transcriptPageRequest(window, edge);
  return next !== undefined && transcriptPageRequestKey(next) !== transcriptPageRequestKey(request);
}

/** Loads older worker transcript pages until an anchor is resident or history is exhausted. */
export async function ensureWorkerTranscriptRevealAnchorLoaded(
  client: LycaonClient,
  appStore: AppStore,
  worker: WorkerTask,
  anchor: TranscriptRevealAnchor,
): Promise<boolean> {
  const sessionId = workerTranscriptKey(worker);
  if (!sessionId) return false;
  const resident = (): boolean => {
    const entry = appStore.state.workerTranscripts[sessionId];
    if (!entry) return false;
    return revealAnchorResident(contiguousWindowRows(entry.window), anchor);
  };
  if (resident()) return true;
  // Only rows without a gap before the tail are shown, so read back from the tail.
  if (appStore.state.workerTranscripts[sessionId]?.window.hasTailGap) {
    appStore.actions.resetOlderWorkerTranscriptPages(sessionId);
    if (resident()) return true;
  }
  while (await loadWorkerTranscriptPage(client, appStore, worker, "older")) {
    if (resident()) return true;
  }
  return resident();
}

/** Resolves the next transcript edge to fetch based on reader position and resident range. */
export function workerTranscriptEdgeInReach(
  resident: TranscriptWindow,
  activity: { top: number; bottom: number },
  viewport: { top: number; bottom: number },
  opts: { fromAbove: boolean },
): TranscriptPageEdge | undefined {
  const reach = LOAD_MORE_VIEWPORTS * (viewport.bottom - viewport.top);
  if (resident.hasMoreBefore) {
    if (opts.fromAbove && activity.top >= viewport.top) return "start";
    if (activity.top < viewport.top && activity.top > viewport.top - reach) return "older";
  }
  if (resident.hasTailGap && activity.bottom < viewport.bottom + reach && activity.bottom > viewport.top) {
    return "newer";
  }
  return undefined;
}

/** Monitors scroll position to load additional worker transcript pages as edges near view. */
export function watchWorkerTranscriptLoadMore(opts: {
  viewport: HTMLElement;
  activity: () => HTMLElement | undefined;
  resident: () => TranscriptWindow | undefined;
  load: (edge: TranscriptPageEdge) => Promise<boolean>;
  onLoading: (edge: TranscriptPageEdge | undefined) => void;
}): { check: () => void; stop: () => void } {
  let stopped = false;
  let inFlight = false;
  let met = false;
  let stalled: string | undefined;
  let failedKey: string | undefined;

  const check = () => {
    if (stopped || inFlight) return;
    const activity = opts.activity();
    const resident = opts.resident();
    if (!activity || !resident || (resident.tail.length === 0 && Object.keys(resident.pages).length === 0)) return;
    const fromAbove = !met;
    met = true;
    const edge = workerTranscriptEdgeInReach(
      resident,
      activity.getBoundingClientRect(),
      opts.viewport.getBoundingClientRect(),
      { fromAbove },
    );
    const request = edge ? transcriptPageRequest(resident, edge) : undefined;
    if (!edge || !request) return;
    const key = transcriptPageRequestKey(request);
    if (key === stalled || key === failedKey) return;
    failedKey = undefined;
    inFlight = true;
    opts.onLoading(edge);
    let shouldContinue = false;
    void opts.load(edge)
      .then((changed) => {
        if (!changed) {
          stalled = key;
        } else {
          shouldContinue = true;
        }
      })
      .catch(() => {
        failedKey = key;
      })
      .finally(() => {
        inFlight = false;
        if (stopped) return;
        opts.onLoading(undefined);
        // Continue once the new rows have laid out.
        if (shouldContinue) {
          scheduleScrollportFrame(opts.viewport, "observe", check);
        }
      });
  };

  const stopScroll = observeScrollportOffset(opts.viewport, () => {
    stalled = undefined;
    failedKey = undefined;
    scheduleScrollportFrame(opts.viewport, "observe", check);
  });
  return {
    check,
    stop: () => {
      stopped = true;
      stopScroll();
      cancelScrollportFrame(opts.viewport, check);
    },
  };
}
