import { snapshot } from "solid-js";
import { mergeSessionMode, sessionReceivesMode, type SessionModeProjection } from "./session-mode-projection.ts";
import { workerTranscriptKey, type WorkerTranscript } from "../worker/worker-transcript.ts";
import type { AppState, AppStore } from "../../store/app-state-model.ts";
import type {
  SessionChatScope,
  SessionChatSnapshot,
} from "./session-chat-snapshot.ts";
import { getAppStateSnapshot } from "../../store/app-state-snapshot.ts";
import {
  clearPersistedLastSessionSnapshotForScope,
  persistLastSessionSnapshot,
} from "./session-chat-persist.ts";
import { flushTranscriptRowHeightsToDisk } from "../transcript/layout/transcript-row-heights-persist.ts";
import { materializeTranscriptWindow } from "../transcript/layout/transcript-window.ts";
import {
  clearTranscriptAnnouncementMemory,
  noteTranscriptAnnouncementBaseline,
} from "../transcript/presentation/transcript-live-announcement.ts";

export const SESSION_CHAT_CACHE_MAX = 8;

const cache = new Map<string, SessionChatSnapshot>();

function scopeKey(scope: SessionChatScope): string {
  return `${scope.projectId}:${scope.sessionId}`;
}

function evictPastCap(): void {
  if (cache.size <= SESSION_CHAT_CACHE_MAX) return;
  const entries = [...cache.entries()].sort(
    (a, b) => a[1].touchedAt - b[1].touchedAt,
  );
  for (const [key] of entries.slice(0, cache.size - SESSION_CHAT_CACHE_MAX)) {
    cache.delete(key);
  }
}

function foregroundScope(appStore: AppStore): SessionChatScope | null {
  const session = appStore.state.currentSession;
  const sessionId = session?.id?.trim();
  const projectId = session?.project_id?.trim();
  if (!sessionId || !projectId) return null;
  return { projectId, sessionId };
}

/** Cloning detaches entries from store proxies. */
function cloneStoreValue<T>(value: T): T {
  return structuredClone(snapshot(value));
}

function snapshotMatchesScope(
  snap: SessionChatSnapshot,
  scope: SessionChatScope,
): boolean {
  const projectId = scope.projectId.trim();
  const sessionId = scope.sessionId.trim();
  if (!projectId || !sessionId) return false;
  if (snap.scope.projectId.trim() !== projectId || snap.scope.sessionId.trim() !== sessionId) {
    return false;
  }
  const snapSessionId = snap.session?.id?.trim();
  const snapProjectId = snap.session?.project_id?.trim();
  if (snapSessionId !== sessionId) return false;
  if (snapProjectId && snapProjectId !== projectId) return false;
  return true;
}

export function putSessionChatCache(snapshot: SessionChatSnapshot): void {
  if (!snapshotMatchesScope(snapshot, snapshot.scope)) return;
  const key = scopeKey(snapshot.scope);
  cache.set(key, { ...snapshot, touchedAt: snapshot.touchedAt });
  evictPastCap();
}

export function applyCachedSessionMode(sessionId: string, projection: SessionModeProjection): void {
  for (const [key, snapshot] of cache) {
    if (!sessionReceivesMode(snapshot.session, sessionId)) continue;
    const session = mergeSessionMode(snapshot.session, projection);
    if (session !== snapshot.session) cache.set(key, { ...snapshot, session });
  }
}

export function getSessionChatCache(
  scope: SessionChatScope,
): SessionChatSnapshot | undefined {
  const key = scopeKey(scope);
  const hit = cache.get(key);
  if (!hit) return undefined;
  if (!snapshotMatchesScope(hit, scope)) {
    cache.delete(key);
    return undefined;
  }
  const refreshed = { ...hit, touchedAt: Date.now() };
  cache.set(key, refreshed);
  return refreshed;
}

export function dropSessionChatCache(scope: SessionChatScope): void {
  cache.delete(scopeKey(scope));
  clearTranscriptAnnouncementMemory(scope.sessionId);
}

export function dropSessionChatCacheForProject(projectId: string): void {
  const pid = projectId.trim();
  if (!pid) return;
  for (const [key, snap] of cache.entries()) {
    if (key.startsWith(`${pid}:`)) {
      cache.delete(key);
      clearTranscriptAnnouncementMemory(snap.scope.sessionId);
    }
  }
}

export function dropSessionChatCacheForSession(sessionId: string): void {
  const id = sessionId.trim();
  if (!id) return;
  for (const [key, snap] of cache.entries()) {
    if (snap.scope.sessionId === id) cache.delete(key);
  }
  clearTranscriptAnnouncementMemory(id);
}

export function clearSessionChatCacheForTests(): void {
  cache.clear();
  clearTranscriptAnnouncementMemory();
}

type CapturableChatState = Pick<AppState,
  "currentSession" | "transcriptSessionId" | "transcript" | "transcriptWatermark" |
  "workers" | "workerTranscripts" | "turnClocks" | "turnLoads" | "queueDraft" |
  "activeWorkflowRun" | "workflowRuns" | "workflowCatalog" | "blueprints" | "pendingCheckpoints"
>;

export function captureSessionChatFromStore(
  { state }: { state: CapturableChatState },
  scope: SessionChatScope,
): SessionChatSnapshot | null {
  const session = state.currentSession;
  if (!session) return null;
  const sessionId = session.id?.trim();
  const projectId = session.project_id?.trim();
  if (!sessionId || !projectId) return null;
  if (sessionId !== scope.sessionId || projectId !== scope.projectId) return null;
  if (state.transcriptSessionId?.trim() !== sessionId) return null;

  const workers = state.workers.filter(
    (w) => w.parent_session_id?.trim() === sessionId,
  );
  const childSessionIds = new Set(workers.map(workerTranscriptKey));
  const workerTranscripts: Record<string, WorkerTranscript> = {};
  for (const [id, entry] of Object.entries(state.workerTranscripts)) {
    if (childSessionIds.has(id)) {
      workerTranscripts[id] = cloneStoreValue(entry);
    }
  }

  const transcript = cloneStoreValue(state.transcript);
  return {
    scope: { projectId, sessionId },
    touchedAt: Date.now(),
    session: cloneStoreValue(session),
    queueDraft: state.queueDraft
      ? cloneStoreValue(state.queueDraft)
      : undefined,
    transcript,
    messages: materializeTranscriptWindow(transcript),
    transcriptWatermark: state.transcriptWatermark,
    turnClocks: cloneStoreValue(Object.values(state.turnClocks)),
    turnLoads: cloneStoreValue(Object.values(state.turnLoads).flat()),
    workers: cloneStoreValue(workers),
    workerTranscripts,
    activeWorkflowRun: state.activeWorkflowRun
      ? cloneStoreValue(state.activeWorkflowRun)
      : undefined,
    workflowRuns: cloneStoreValue(state.workflowRuns),
    workflowCatalog: cloneStoreValue(state.workflowCatalog),
    blueprints: cloneStoreValue(state.blueprints),
    pendingCheckpoints: cloneStoreValue(state.pendingCheckpoints),
  };
}

function isPersistedSelectionScope(scope: SessionChatScope): boolean {
  const state = getAppStateSnapshot();
  return (
    state.lastActiveProjectId?.trim() === scope.projectId &&
    state.lastActiveSessionId?.trim() === scope.sessionId
  );
}

/** Cache the outgoing or active chat in memory without altering persisted cold-boot selection. */
export function cacheSessionChatFromStore(
  appStore: AppStore,
  scope?: SessionChatScope,
): void {
  const resolved = scope ?? foregroundScope(appStore);
  if (!resolved) return;
  const snap = captureSessionChatFromStore(appStore, resolved);
  if (snap) {
    putSessionChatCache(snap);
    void flushTranscriptRowHeightsToDisk().catch(() => undefined);
  }
}

export function rememberSessionChatFromStore(
  appStore: AppStore,
  scope?: SessionChatScope,
): void {
  const resolved = scope ?? foregroundScope(appStore);
  if (!resolved) return;
  const snap = captureSessionChatFromStore(appStore, resolved);
  if (snap) {
    putSessionChatCache(snap);
    if (isPersistedSelectionScope(snap.scope)) {
      void persistLastSessionSnapshot(snap).catch(() => undefined);
    }
    void flushTranscriptRowHeightsToDisk().catch(() => undefined);
  }
}

/** Apply a saved or cached chat snapshot, dropping it and warning once on failure. */
export function applySessionChatSnapshot(
  appStore: AppStore,
  snapshot: SessionChatSnapshot,
): boolean {
  try {
    appStore.actions.restoreSessionChatSnapshot(snapshot);
    return true;
  } catch (err) {
    console.warn("[session-chat-cache] ignoring unreadable chat snapshot", err);
    dropSessionChatCache(snapshot.scope);
    void clearPersistedLastSessionSnapshotForScope(snapshot.scope).catch(() => undefined);
    return false;
  }
}

/** Install an LRU snapshot so the store names this session. */
export function restoreCachedSessionChat(
  appStore: AppStore,
  scope: SessionChatScope,
): boolean {
  const cached = getSessionChatCache(scope);
  if (!cached || !snapshotMatchesScope(cached, scope)) return false;
  noteTranscriptAnnouncementBaseline(cached.scope.sessionId, cached.messages);
  if (!applySessionChatSnapshot(appStore, cached)) return false;
  return appStore.state.currentSession?.id?.trim() === scope.sessionId.trim();
}
