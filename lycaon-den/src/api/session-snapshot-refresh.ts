import { applyCachedSessionMode } from "../chat/session/session-chat-cache.ts";
import type { AppStore } from "../store/app-state-model.ts";
import type { LycaonClient } from "./client.ts";

const readsByContext = new WeakMap<object, Map<string, object>>();
const appliedVersionsByContext = new WeakMap<object, Map<string, number>>();
const clearVersionByContext = new WeakMap<object, number>();

function pendingReads(context: object): Map<string, object> {
  let reads = readsByContext.get(context);
  if (!reads) {
    reads = new Map();
    readsByContext.set(context, reads);
  }
  return reads;
}

function appliedVersions(context: object): Map<string, number> {
  let versions = appliedVersionsByContext.get(context);
  if (!versions) {
    versions = new Map();
    appliedVersionsByContext.set(context, versions);
  }
  return versions;
}

function bumpAppliedVersion(context: object, sessionId: string): void {
  const versions = appliedVersions(context);
  versions.set(sessionId, (versions.get(sessionId) ?? 0) + 1);
}

function readAppliedVersion(context: object, sessionId: string): number {
  return appliedVersionsByContext.get(context)?.get(sessionId) ?? 0;
}

function readClearVersion(context: object): number {
  return clearVersionByContext.get(context) ?? 0;
}

export function resetSessionSnapshotReads(context: object): void {
  readsByContext.delete(context);
  appliedVersionsByContext.delete(context);
  clearVersionByContext.delete(context);
}

export function hasPendingSessionSnapshotRead(
  context: object,
  sessionId: string,
): boolean {
  return readsByContext.get(context)?.has(sessionId) === true;
}

/** Tracks the active backend generation without claiming a session snapshot read slot. */
export function captureBackendReadGuard(appStore: AppStore): () => boolean {
  const context = appStore.actions;
  const reads = pendingReads(context);
  return () => readsByContext.get(context) === reads;
}

export function sessionSnapshotReadFence(context: object) {
  const reads = pendingReads(context);
  return {
    invalidate: (sessionId: string): void => {
      reads.delete(sessionId);
      bumpAppliedVersion(context, sessionId);
    },
    clear: (): void => {
      reads.clear();
      clearVersionByContext.set(context, readClearVersion(context) + 1);
    },
  };
}

export function beginSessionSnapshotRead(appStore: AppStore, sessionId: string) {
  const context = appStore.actions;
  const sessionViewEpoch = appStore.state.sessionViewEpoch;
  const activity = appStore.state.sessionActivity[sessionId];
  const startAppliedVersion = readAppliedVersion(context, sessionId);
  const startClearVersion = readClearVersion(context);
  const reads = pendingReads(context);
  const request = {};
  reads.set(sessionId, request);
  const isSameBackend = () => readsByContext.get(context) === reads;
  const isUnchanged = () =>
    isSameBackend() &&
    reads.get(sessionId) === request &&
    appStore.state.sessionActivity[sessionId] === activity;
  return {
    isSameBackend,
    isUnchanged,
    hasAppliedUpdate: () =>
      !isSameBackend() ||
      readAppliedVersion(context, sessionId) !== startAppliedVersion ||
      readClearVersion(context) !== startClearVersion ||
      appStore.state.sessionActivity[sessionId] !== activity,
    isCurrent: () =>
      isUnchanged() &&
      appStore.state.sessionViewEpoch === sessionViewEpoch &&
      appStore.state.currentSession?.id === sessionId,
    markApplied: () => {
      if (isSameBackend()) bumpAppliedVersion(context, sessionId);
    },
    finish: () => {
      if (reads.get(sessionId) === request) reads.delete(sessionId);
    },
  };
}

/** A newer request or accepted event supersedes an in-flight snapshot read. */
export async function refreshSessionSnapshot(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  shouldApply: () => boolean = () => true,
): Promise<void> {
  const read = beginSessionSnapshotRead(appStore, sessionId);
  try {
    const session = await client.getSession(sessionId);
    if (read.isCurrent() && shouldApply()) {
      read.markApplied();
      applyCachedSessionMode(sessionId, session);
      appStore.actions.mergeSession(session);
    }
  } finally {
    read.finish();
  }
}
