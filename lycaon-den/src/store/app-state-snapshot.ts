import {
  EMPTY_APP_STATE_V1,
  type AppStatePatch,
  type DenAppStateV1,
  type DenDisplayPrefs,
  type PersistedUnfinishedRewind,
  type UnfinishedRewindsPatch,
} from "../../shared/app-state-types.ts";
import { loadAppState, patchAppState } from "../platform/persistence/app-state.ts";

let snapshot: DenAppStateV1 = { ...EMPTY_APP_STATE_V1 };
let persistedSnapshot: DenAppStateV1 = { ...EMPTY_APP_STATE_V1 };
let snapshotRevision = 0;

const APP_STATE_WRITE_DEBOUNCE_MS = 250;
const APP_STATE_WRITE_MAX_DELAY_MS = 2_000;

let pendingPatch: AppStatePatch | null = null;
let inFlightPatch: AppStatePatch | null = null;
let flushing: Promise<void> | null = null;
let flushTimer: ReturnType<typeof setTimeout> | undefined;
let firstQueuedAt = 0;
let waiters: Array<{ resolve: () => void; reject: (error: unknown) => void }> = [];
let retryBlocked = false;
let queuedDuringFlush = false;

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function mergePendingPatches(
  older: AppStatePatch | null,
  newer: AppStatePatch | null,
): AppStatePatch | null {
  if (!older) return newer;
  if (!newer) return older;
  const merged: AppStatePatch = { ...older, ...newer };
  if (isRecord(older.display) && isRecord(newer.display)) {
    merged.display = { ...older.display, ...newer.display } as DenDisplayPrefs;
  }
  if (isRecord(older.unfinishedRewinds) && isRecord(newer.unfinishedRewinds)) {
    merged.unfinishedRewinds = {
      ...older.unfinishedRewinds,
      ...newer.unfinishedRewinds,
    } as UnfinishedRewindsPatch;
  }
  return merged;
}

/** In-memory app state shared by every store. */
export function getAppStateSnapshot(): DenAppStateV1 {
  return snapshot;
}

/** Last app state confirmed written to or loaded from storage. */
export function getPersistedAppStateSnapshot(): DenAppStateV1 {
  return persistedSnapshot;
}

/** Whether a key's snapshot value may not have reached disk yet. */
export function appStateUnwritten(key: keyof DenAppStateV1): boolean {
  return (
    (inFlightPatch !== null && key in inFlightPatch) ||
    (pendingPatch !== null && key in pendingPatch)
  );
}

/**
 * Merges a peer window's `display` broadcast onto the local snapshot without
 * overwriting display fields that still have an unwritten local edit.
 */
export function mergePeerDisplayPatch(
  current: DenDisplayPrefs | undefined,
  peer: Record<string, unknown>,
): Record<string, unknown> {
  const merged: Record<string, unknown> = { ...(current ?? {}), ...peer };
  const inFlightDisplay = inFlightPatch && isRecord(inFlightPatch.display) ? inFlightPatch.display : null;
  const pendingDisplay = pendingPatch && isRecord(pendingPatch.display) ? pendingPatch.display : null;
  if (inFlightDisplay) {
    for (const [k, v] of Object.entries(inFlightDisplay)) {
      merged[k] = v;
    }
  }
  if (pendingDisplay) {
    for (const [k, v] of Object.entries(pendingDisplay)) {
      merged[k] = v;
    }
  }
  return merged;
}

/**
 * Merges a peer window's `unfinishedRewinds` broadcast onto the local snapshot,
 * adopting peer additions and deletions while preserving unwritten local per-chat edits.
 */
export function mergePeerUnfinishedRewindsPatch(
  peer: Record<string, unknown> | null,
): Record<string, unknown> | undefined {
  const merged: Record<string, unknown> = {};
  if (peer) {
    for (const [k, v] of Object.entries(peer)) {
      if (v !== null) merged[k] = v;
    }
  }
  const overlay = (patch: AppStatePatch | null) => {
    const slice = patch && isRecord(patch.unfinishedRewinds) ? patch.unfinishedRewinds : null;
    if (!slice) return;
    for (const [k, v] of Object.entries(slice)) {
      if (v === null) delete merged[k];
      else merged[k] = v;
    }
  };
  overlay(inFlightPatch);
  overlay(pendingPatch);
  return Object.keys(merged).length > 0 ? merged : undefined;
}

export function setAppStateSnapshot(next: DenAppStateV1): void {
  snapshot = next;
  persistedSnapshot = next;
  snapshotRevision++;
}

export function resetAppStateSnapshotForTests(
  next: DenAppStateV1 = { ...EMPTY_APP_STATE_V1 },
): void {
  snapshot = next;
  persistedSnapshot = next;
  snapshotRevision = 0;
  pendingPatch = null;
  inFlightPatch = null;
  flushing = null;
  clearTimeout(flushTimer);
  flushTimer = undefined;
  firstQueuedAt = 0;
  waiters = [];
  retryBlocked = false;
  queuedDuringFlush = false;
}

export async function loadSharedAppState(): Promise<DenAppStateV1> {
  // Disk cannot supersede preferences still waiting to be written.
  if (pendingPatch !== null || flushing !== null) return snapshot;
  const revisionAtStart = snapshotRevision;
  const loaded = await loadAppState();
  if (revisionAtStart !== snapshotRevision) {
    return snapshot;
  }
  snapshot = loaded;
  persistedSnapshot = loaded;
  return snapshot;
}

export function persistAppState(
  partial: Partial<DenAppStateV1>,
): Promise<void> {
  const patch: AppStatePatch = {};
  const next: DenAppStateV1 = { ...snapshot };

  for (const key of Object.keys(partial) as (keyof DenAppStateV1)[]) {
    if (key === "version") continue;
    const value = partial[key];
    if (key === "display" && isRecord(value)) {
      patch.display = { ...value } as DenDisplayPrefs;
      next.display = { ...(snapshot.display ?? {}), ...value } as DenDisplayPrefs;
      continue;
    }
    // Undefined values become null deletions in the host patch.
    (patch as Record<string, unknown>)[key] = value === undefined ? null : value;
    if (value === undefined) delete next[key];
    else (next as Record<string, unknown>)[key] = value;
  }

  snapshot = next;
  snapshotRevision++;

  pendingPatch = mergePendingPatches(pendingPatch, patch);
  if (flushing !== null) {
    queuedDuringFlush = true;
  }
  const persisted = new Promise<void>((resolve, reject) => {
    waiters.push({ resolve, reject });
  });
  scheduleFlush();
  return persisted;
}

/** Updates only the named chat entries in `unfinishedRewinds` without touching other chats. */
export function patchUnfinishedRewinds(
  changes: UnfinishedRewindsPatch,
): Promise<void> {
  const entries = Object.entries(changes);
  if (entries.length === 0) return Promise.resolve();

  const nextRewinds: Record<string, PersistedUnfinishedRewind> = {
    ...(snapshot.unfinishedRewinds ?? {}),
  };
  for (const [sessionId, entry] of entries) {
    if (entry === null) delete nextRewinds[sessionId];
    else nextRewinds[sessionId] = entry;
  }

  const next: DenAppStateV1 = { ...snapshot };
  if (Object.keys(nextRewinds).length > 0) next.unfinishedRewinds = nextRewinds;
  else delete next.unfinishedRewinds;

  snapshot = next;
  snapshotRevision++;

  pendingPatch = mergePendingPatches(pendingPatch, {
    unfinishedRewinds: { ...changes },
  });
  if (flushing !== null) {
    queuedDuringFlush = true;
  }
  const persisted = new Promise<void>((resolve, reject) => {
    waiters.push({ resolve, reject });
  });
  scheduleFlush();
  return persisted;
}

async function drainPendingPatches(): Promise<void> {
  while (pendingPatch !== null) {
    const patch = pendingPatch;
    pendingPatch = null;
    inFlightPatch = patch;
    queuedDuringFlush = false;
    const batchWaiters = waiters;
    waiters = [];
    const revisionAtWrite = snapshotRevision;
    let merged: DenAppStateV1;
    try {
      merged = await patchAppState(patch, snapshot);
    } catch (error) {
      inFlightPatch = null;
      pendingPatch = mergePendingPatches(patch, pendingPatch);
      for (const waiter of batchWaiters) waiter.reject(error);
      if (!queuedDuringFlush) {
        const failed = waiters;
        waiters = [];
        for (const waiter of failed) waiter.reject(error);
      }
      throw error;
    }
    inFlightPatch = null;
    persistedSnapshot = merged;
    if (snapshotRevision === revisionAtWrite) {
      snapshot = merged;
    }
    for (const waiter of batchWaiters) waiter.resolve();
  }
}

function scheduleFlush(): void {
  if (flushing) return;
  retryBlocked = false;
  const now = Date.now();
  if (firstQueuedAt === 0) firstQueuedAt = now;
  clearTimeout(flushTimer);
  const remaining = Math.max(0, APP_STATE_WRITE_MAX_DELAY_MS - (now - firstQueuedAt));
  flushTimer = setTimeout(() => {
    flushTimer = undefined;
    void flushAppState().catch(() => undefined);
  }, Math.min(APP_STATE_WRITE_DEBOUNCE_MS, remaining));
}

export function flushAppState(): Promise<void> {
  clearTimeout(flushTimer);
  flushTimer = undefined;
  firstQueuedAt = 0;
  if (flushing) return flushing;
  retryBlocked = false;
  flushing = Promise.resolve()
    .then(() => drainPendingPatches())
    .catch((error) => {
      if (!queuedDuringFlush) {
        retryBlocked = true;
      }
      throw error;
    })
    .finally(() => {
      flushing = null;
      if (pendingPatch !== null && !retryBlocked) {
        scheduleFlush();
      }
    });
  return flushing;
}
