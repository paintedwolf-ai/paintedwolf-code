import type { LycaonClient } from "../../api/client.ts";
import { KeyedLatestOperation } from "../../shared/latest-operation.ts";
import type {
  PreviewActionOverlay,
  PreviewAttachment,
  PreviewEvent,
} from "../../api/types.ts";

export type LivePreviewSnapshot = {
  /** Transcript session in which this projection renders. */
  sessionId: string;
  /** Session that actually holds the page and controls any recording. */
  holderSessionId: string;
  parentSessionId?: string;
  pageId: string;
  assistantMessageId: string;
  toolCallId: string;
  live: boolean;
  seq: number;
  /** Store arrival order, comparable across pages. */
  revision: number;
  /** Sequence of the newest JPEG frame; non-frame events do not advance it. */
  frameSeq?: number;
  jpegB64?: string;
  mime?: string;
  width?: number;
  height?: number;
  url?: string;
  title?: string;
  idle?: boolean;
  action?: PreviewActionOverlay | null;
};

const bySession = new Map<string, Map<string, LivePreviewSnapshot>>();
const pageInvocation = new Map<string, string>();
const pageSeq = new Map<string, number>();
const refreshOps = new KeyedLatestOperation<string>();
const listeners = new Set<() => void>();
let revision = 0;

/** Map insertion order tracks session recency. */
const PREVIEW_SESSION_CAP = 64;

/** Completed snapshots retain their last frame; live pages are exempt from eviction. */
const PREVIEW_INVOCATIONS_PER_SESSION_CAP = 32;

function touchSession(sessionId: string): void {
  const map = bySession.get(sessionId);
  if (!map) return;
  bySession.delete(sessionId);
  bySession.set(sessionId, map);
}

function evictSession(sessionId: string, retireWatches = false): void {
  bySession.delete(sessionId);
  for (const [presentationId, map] of bySession) {
    for (const [key, snapshot] of map) {
      if (snapshot.holderSessionId === sessionId) map.delete(key);
    }
    if (map.size === 0) bySession.delete(presentationId);
  }
  const prefix = `${sessionId}\u0000`;
  for (const key of pageInvocation.keys()) {
    if (key.startsWith(prefix)) pageInvocation.delete(key);
  }
  for (const key of pageSeq.keys()) {
    if (key.startsWith(prefix)) pageSeq.delete(key);
  }
  if (retireWatches) {
    // Only actual session retirement drains host watches; cache-pressure
    // trimming in trimSessions() drops snapshots without killing active watches.
    for (const [map, client] of [...activeWatchMaps]) {
      for (const [key, state] of [...map]) {
        if (!key.startsWith(prefix)) continue;
        state.holds.clear();
        state.version += 1;
        const pid = key.slice(prefix.length);
        reconcilePreviewWatch(client, map, key, sessionId, pid);
      }
    }
  }
  refreshOps.invalidate(sessionId);
}

function trimSessions(): void {
  while (bySession.size > PREVIEW_SESSION_CAP) {
    const oldest = bySession.keys().next().value;
    if (oldest === undefined) return;
    evictSession(oldest);
  }
}

function trimInvocations(map: Map<string, LivePreviewSnapshot>): void {
  if (map.size <= PREVIEW_INVOCATIONS_PER_SESSION_CAP) return;
  const finished = [...map.entries()]
    .filter(([, snap]) => !snap.live)
    .sort((left, right) => left[1].revision - right[1].revision);
  for (const [key] of finished) {
    if (map.size <= PREVIEW_INVOCATIONS_PER_SESSION_CAP) return;
    map.delete(key);
  }
}

function notify(): void {
  for (const listener of listeners) listener();
}

function invocationKey(assistantMessageId: string, toolCallId: string): string {
  return `${assistantMessageId.trim()}\u0000${toolCallId.trim()}`;
}

function physicalPageKey(holderSessionId: string, pageId: string): string {
  return `${holderSessionId.trim()}\u0000${pageId.trim()}`;
}

function sessionMap(sessionId: string): Map<string, LivePreviewSnapshot> {
  const sid = sessionId.trim();
  let map = bySession.get(sid);
  if (!map) {
    map = new Map();
    bySession.set(sid, map);
  }
  return map;
}

function presentationSessions(
  holderSessionId: string,
  parentSessionId?: string,
): string[] {
  const sessions = new Set<string>();
  if (holderSessionId.trim()) sessions.add(holderSessionId.trim());
  if (parentSessionId?.trim()) sessions.add(parentSessionId.trim());
  return [...sessions];
}

function snapshotForPhysicalPage(
  holderSessionId: string,
  pageId: string,
  activeKey: string,
): LivePreviewSnapshot | undefined {
  const snap = bySession.get(holderSessionId.trim())?.get(activeKey);
  return snap?.pageId === pageId.trim() ? snap : undefined;
}

function finishInvocation(
  holderSessionId: string,
  pageId: string,
  activeKey: string,
): LivePreviewSnapshot | undefined {
  let holderSnapshot: LivePreviewSnapshot | undefined;
  for (const map of bySession.values()) {
    const snap = map.get(activeKey);
    if (
      !snap ||
      snap.holderSessionId !== holderSessionId ||
      snap.pageId !== pageId
    ) {
      continue;
    }
    const ended = {
      ...snap,
      live: false,
      action: null,
      revision: ++revision,
    };
    map.set(activeKey, ended);
    if (ended.sessionId === holderSessionId) holderSnapshot = ended;
  }
  return holderSnapshot;
}

type PreviewState = PreviewEvent | PreviewAttachment;

function applyPreviewState(state: PreviewState, fromAttachment: boolean): void {
  const holderSessionId = state.session_id?.trim();
  const pageId = state.page_id?.trim();
  const assistantMessageId = state.assistant_message_id?.trim();
  const toolCallId = state.tool_call_id?.trim();
  if (!holderSessionId || !pageId || !assistantMessageId || !toolCallId) return;

  const physicalKey = physicalPageKey(holderSessionId, pageId);
  const seq = "seq" in state ? state.seq : 0;
  const lastSeq = pageSeq.get(physicalKey);
  if (!fromAttachment && lastSeq != null && seq <= lastSeq) return;
  if (fromAttachment && lastSeq != null) return;
  pageSeq.set(physicalKey, seq);

  const nextInvocationKey = invocationKey(assistantMessageId, toolCallId);
  const previousInvocationKey = pageInvocation.get(physicalKey);
  let previous = previousInvocationKey
    ? snapshotForPhysicalPage(holderSessionId, pageId, previousInvocationKey)
    : undefined;
  if (previousInvocationKey && previousInvocationKey !== nextInvocationKey) {
    previous =
      finishInvocation(holderSessionId, pageId, previousInvocationKey) ?? previous;
  }

  const op = "op" in state ? state.op : "attach";
  const parentSessionId = state.parent_session_id?.trim() || undefined;
  const existing = bySession.get(holderSessionId)?.get(nextInvocationKey);
  const inherited =
    previousInvocationKey !== nextInvocationKey ? previous : existing;
  const live = op !== "detach";
  const base: LivePreviewSnapshot = {
    sessionId: holderSessionId,
    holderSessionId,
    parentSessionId,
    pageId,
    assistantMessageId,
    toolCallId,
    live,
    seq,
    revision: ++revision,
    frameSeq:
      op === "frame" && "jpeg_b64" in state && state.jpeg_b64
        ? seq
        : inherited?.frameSeq,
    jpegB64:
      op === "frame" && "jpeg_b64" in state && state.jpeg_b64
        ? state.jpeg_b64
        : inherited?.jpegB64,
    mime: ("mime" in state ? state.mime : undefined) ?? inherited?.mime,
    width: state.width ?? inherited?.width,
    height: state.height ?? inherited?.height,
    url: state.url ?? inherited?.url,
    title: state.title ?? inherited?.title,
    idle: state.idle ?? inherited?.idle,
    action:
      op === "action" && "action" in state
        ? (state.action ?? null)
        : op === "detach"
          ? null
          : inherited?.action ?? null,
  };

  for (const sessionId of presentationSessions(holderSessionId, parentSessionId)) {
    const map = sessionMap(sessionId);
    map.set(nextInvocationKey, { ...base, sessionId });
    trimInvocations(map);
    touchSession(sessionId);
  }
  trimSessions();
  if (live) pageInvocation.set(physicalKey, nextInvocationKey);
  else pageInvocation.delete(physicalKey);
  notify();
}

/** Apply one invocation-scoped preview event. */
export function applyPreviewEvent(event: PreviewEvent): void {
  applyPreviewState(event, false);
}

/** Apply one held-page attachment. */
export function applyPreviewAttachment(attachment: PreviewAttachment): void {
  applyPreviewState(attachment, true);
}

export function getPreviewForInvocation(
  sessionId: string,
  assistantMessageId: string,
  toolCallId: string,
): LivePreviewSnapshot | undefined {
  return bySession
    .get(sessionId.trim())
    ?.get(invocationKey(assistantMessageId, toolCallId));
}

function newest(
  values: Iterable<LivePreviewSnapshot>,
  holderSessionId?: string,
): LivePreviewSnapshot | undefined {
  const holder = holderSessionId?.trim();
  let latest: LivePreviewSnapshot | undefined;
  for (const snap of values) {
    if (holder && snap.holderSessionId !== holder) continue;
    if (!latest || snap.revision > latest.revision) latest = snap;
  }
  return latest;
}

/** Every currently attached page projected into a session. */
export function getLivePreviewsForSession(
  sessionId: string,
): LivePreviewSnapshot[] {
  const map = bySession.get(sessionId.trim());
  if (!map) return [];
  return [...map.values()]
    .filter((snapshot) => snapshot.live)
    .sort((left, right) => left.revision - right.revision);
}

/** Parent tool-row mirror for one worker-held page stream. */
export function getLatestPreviewForHolder(
  sessionId: string,
  holderSessionId: string,
): LivePreviewSnapshot | undefined {
  const map = bySession.get(sessionId.trim());
  return map ? newest(map.values(), holderSessionId) : undefined;
}

export function subscribeLivePreviewStore(listener: () => void): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

type PreviewSnapshotClient = Pick<LycaonClient, "listSessionPreviews">;

/** Restore held-page identity from a host snapshot. */
export async function refreshLivePreviewSnapshots(
  client: PreviewSnapshotClient,
  sessionId: string,
): Promise<void> {
  const sid = sessionId.trim();
  if (!sid) return;
  const token = refreshOps.begin(sid);
  try {
    const attachments = await client.listSessionPreviews(sid);
    if (!token.isCurrent()) return;
    for (const attachment of attachments) applyPreviewAttachment(attachment);
    resyncPreviewWatches(sid);
  } finally {
    token.finish();
  }
}

function resyncPreviewWatches(sessionId: string): void {
  const prefix = `${sessionId}\u0000`;
  for (const [map, watchClient] of activeWatchMaps) {
    for (const [key, state] of map) {
      if (!key.startsWith(prefix) || state.holds.size === 0) continue;
      state.synced = undefined;
      state.version += 1;
      reconcilePreviewWatch(watchClient, map, key, sessionId, key.slice(prefix.length));
    }
  }
}

type PreviewWatchClient = Pick<LycaonClient, "watchPreview">;

type WatchSyncState = {
  holds: Set<symbol>;
  inFlight: boolean;
  synced: boolean | undefined;
  version: number;
};

let watchStateByClient = new WeakMap<PreviewWatchClient, Map<string, WatchSyncState>>();
const activeWatchMaps = new Map<Map<string, WatchSyncState>, PreviewWatchClient>();

function watchMapForClient(client: PreviewWatchClient): Map<string, WatchSyncState> {
  let map = watchStateByClient.get(client);
  if (!map) {
    map = new Map();
    watchStateByClient.set(client, map);
  }
  return map;
}

function deleteWatchKey(map: Map<string, WatchSyncState>, key: string): void {
  map.delete(key);
  if (map.size === 0) activeWatchMaps.delete(map);
}

function reconcilePreviewWatch(
  client: PreviewWatchClient,
  map: Map<string, WatchSyncState>,
  key: string,
  sid: string,
  pid: string,
): void {
  const state = map.get(key);
  if (!state || state.inFlight) return;
  const desired = state.holds.size > 0;
  if (state.synced === desired) {
    if (!desired) deleteWatchKey(map, key);
    return;
  }
  state.inFlight = true;
  const attemptVersion = state.version;
  void client
    .watchPreview(sid, { watching: desired, page_id: pid })
    .then(
      () => {
        state.inFlight = false;
        if (map.get(key) !== state) return;
        state.synced = desired;
        reconcilePreviewWatch(client, map, key, sid, pid);
      },
      () => {
        state.inFlight = false;
        if (map.get(key) !== state) return;
        state.synced = undefined;
        // If hold state changed while the failed request was pending, converge
        // toward the latest intention; otherwise stop and let the next hold retry.
        if (state.version !== attemptVersion) {
          reconcilePreviewWatch(client, map, key, sid, pid);
        } else if (state.holds.size === 0) {
          deleteWatchKey(map, key);
        }
      },
    );
}

/** Refcount and serialize one visible page watch per client; concurrent pages remain independent. */
export function acquirePreviewWatch(
  client: PreviewWatchClient,
  sessionId: string,
  pageId: string,
): () => void {
  const sid = sessionId.trim();
  const pid = pageId.trim();
  if (!sid || !pid) return () => {};
  const key = `${sid}\u0000${pid}`;
  const map = watchMapForClient(client);
  let state = map.get(key);
  if (!state) {
    state = { holds: new Set(), inFlight: false, synced: undefined, version: 0 };
    map.set(key, state);
    activeWatchMaps.set(map, client);
  }
  const token = Symbol("preview-watch");
  state.holds.add(token);
  state.version += 1;
  reconcilePreviewWatch(client, map, key, sid, pid);
  return () => {
    const current = map.get(key);
    if (!current?.holds.delete(token)) return;
    current.version += 1;
    reconcilePreviewWatch(client, map, key, sid, pid);
  };
}

/** Forget projections and drain active watches associated with a retired session. */
export function forgetLivePreviewSession(sessionId: string): void {
  const sid = sessionId.trim();
  if (!sid) return;
  evictSession(sid, true);
  notify();
}

export function resetLivePreviewStoreForTests(): void {
  bySession.clear();
  pageInvocation.clear();
  pageSeq.clear();
  listeners.clear();
  watchStateByClient = new WeakMap();
  activeWatchMaps.clear();
  refreshOps.invalidateAll();
  revision = 0;
}

export function frameSrc(snap: LivePreviewSnapshot | undefined): string | null {
  if (!snap?.jpegB64) return null;
  const mime = snap.mime?.trim() || "image/jpeg";
  return `data:${mime};base64,${snap.jpegB64}`;
}
