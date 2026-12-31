/** Project-scoped live state for background commands in the Running context pane. */

import { createSignal } from "solid-js";
import type { LycaonClient } from "../api/client.ts";
import type {
  ProjectBackgroundEvent,
  ProjectBackgroundProcess,
  ProjectBackgroundProcessListResponse,
  SessionEvent,
} from "../api/types.ts";
import { SESSION_EVENT_ACTION } from "../api/vocab.generated.ts";

export type ProjectBackgroundChatGroup = {
  readonly sessionId: string;
  readonly sessionTitle?: string;
  readonly sessionArchived: boolean;
  readonly processes: readonly ProjectBackgroundProcess[];
};

export type ProjectBackgroundView = {
  readonly projectId: string;
  readonly hydrated: boolean;
  readonly loading: boolean;
  readonly error: string | null;
  readonly runningCount: number;
  readonly runningGroups: readonly ProjectBackgroundChatGroup[];
  readonly recentlyEnded: readonly ProjectBackgroundProcess[];
  readonly stoppingIds: ReadonlySet<string>;
  readonly stopErrors: ReadonlyMap<string, string>;
};

type SessionPatch = {
  session_title?: string;
  session_archived?: boolean;
};

type SessionPatchEntry = SessionPatch & {
  seq: number;
};

type PendingProcessDelta = {
  maxRevision: number;
  sessionId?: string;
  running?: boolean;
  liveness?: ProjectBackgroundProcess["liveness"];
  hasLiveness?: boolean;
  ports?: ProjectBackgroundProcess["ports"];
  exit_code?: number;
  termination_reason?: ProjectBackgroundProcess["termination_reason"];
  ended?: boolean;
  endedAt?: string;
};

type ProjectState = {
  processes: Map<string, ProjectBackgroundProcess>;
  /** Newest event revision applied per process id since the stream opened. */
  revisions: Map<string, number>;
  /** Merged partial updates for processes not yet present in `processes`. */
  pendingDeltas: Map<string, PendingProcessDelta>;
  /** Events received while a resync fetch is in flight (including new-epoch events). */
  resyncBuffer: ProjectBackgroundEvent[];
  resyncBufferOverflowed: boolean;
  resyncInFlight: boolean;
  /** Client owning the active resync fetch; used to retain vs fence buffered events. */
  resyncClient: LycaonClient | null;
  /** True when the active resync fetch was started as a reconnect. */
  resyncReconnect: boolean;
  /** Caller-supplied token identifying one connection/interruption for reconnect sharing. */
  resyncReconnectToken: unknown;
  /** True when the active resync started while another read on the same client was already in flight. */
  resyncStartedWithPriorRead: boolean;
  /** Number of list reads currently in flight on this project (resync + metadata refresh). */
  activeReads: number;
  /** Client that started the most recent in-flight list read. */
  lastReadClient: LycaonClient | null;
  /** Patch sequence captured when the active shared read actually started. */
  sharedReadPatchSeq: number | null;
  /** Coalesces unknown-process hydration requests and prevents refresh loops. */
  hydrateInFlight: boolean;
  lastHydrateAttemptRevision: number;
  /** Events at or below the last snapshot's revision are already reflected. */
  floor: number;
  generation: number;
  snapshotSeq: number;
  lastCommittedSnapshotSeq: number;
  patchSeq: number;
  hydrated: boolean;
  loading: boolean;
  error: string | null;
  stoppingIds: Set<string>;
  stopErrors: Map<string, string>;
  sessionPatches: Map<string, SessionPatchEntry>;
  /** Process IDs whose "started" event arrived before hydration (not part of summary fallback). */
  preHydrationStartedIds: Set<string>;
  /** Monotonic millisecond clock for synthetic ended_at timestamps on ended events lacking one. */
  lastSyntheticEndMs: number;
};

const MAX_RECENTLY_ENDED = 32;
const MAX_PENDING_DELTAS = 256;
const MAX_SESSION_PATCHES = 256;
const MAX_RESYNC_BUFFER = 512;
const EMPTY_SET: ReadonlySet<string> = new Set();
const EMPTY_MAP: ReadonlyMap<string, string> = new Map();

function emptyView(projectId: string): ProjectBackgroundView {
  return {
    projectId,
    hydrated: false,
    loading: false,
    error: null,
    runningCount: 0,
    runningGroups: [],
    recentlyEnded: [],
    stoppingIds: EMPTY_SET,
    stopErrors: EMPTY_MAP,
  };
}

const states = new Map<string, ProjectState>();
const published = new Map<string, ProjectBackgroundView>();
const [viewVersion, bumpViewVersion] = createSignal(0);
const projectBackgroundEventListeners = new Set<
  (ev: ProjectBackgroundEvent) => void
>();

/** Subscribes to live `project.background` events as they are applied. */
export function onProjectBackgroundEvent(
  cb: (ev: ProjectBackgroundEvent) => void,
): () => void {
  projectBackgroundEventListeners.add(cb);
  return () => {
    projectBackgroundEventListeners.delete(cb);
  };
}

function state(projectId: string): ProjectState {
  let found = states.get(projectId);
  if (!found) {
    found = {
      processes: new Map(),
      revisions: new Map(),
      pendingDeltas: new Map(),
      resyncBuffer: [],
      resyncBufferOverflowed: false,
      resyncInFlight: false,
      resyncClient: null,
      resyncReconnect: false,
      resyncReconnectToken: undefined,
      resyncStartedWithPriorRead: false,
      activeReads: 0,
      lastReadClient: null,
      sharedReadPatchSeq: null,
      hydrateInFlight: false,
      lastHydrateAttemptRevision: 0,
      floor: 0,
      generation: 0,
      snapshotSeq: 0,
      lastCommittedSnapshotSeq: 0,
      patchSeq: 0,
      hydrated: false,
      loading: false,
      error: null,
      stoppingIds: new Set(),
      stopErrors: new Map(),
      sessionPatches: new Map(),
      preHydrationStartedIds: new Set(),
      lastSyntheticEndMs: 0,
    };
    states.set(projectId, found);
  }
  return found;
}

function setBounded<K, V>(map: Map<K, V>, key: K, value: V, limit: number): void {
  if (map.has(key)) {
    map.delete(key);
  } else if (map.size >= limit) {
    const oldest = map.keys().next().value;
    if (oldest !== undefined) map.delete(oldest);
  }
  map.set(key, value);
}

function nextMonotonicEndIso(s: ProjectState): string {
  const nextMs = Math.max(Date.now(), s.lastSyntheticEndMs + 1);
  s.lastSyntheticEndMs = nextMs;
  return new Date(nextMs).toISOString();
}

function mergePendingDelta(
  prev: PendingProcessDelta | undefined,
  event: ProjectBackgroundEvent,
  s: ProjectState,
): PendingProcessDelta {
  const sessionId = event.session_id.trim() || prev?.sessionId;
  const next: PendingProcessDelta = {
    ...(prev ?? { maxRevision: event.revision }),
    maxRevision: Math.max(prev?.maxRevision ?? 0, event.revision),
    ...(sessionId ? { sessionId } : {}),
    running: event.running,
  };
  if (event.running) {
    if (event.liveness !== undefined) {
      next.liveness = event.liveness;
      next.hasLiveness = true;
    }
    next.ended = false;
    next.endedAt = undefined;
  } else {
    next.liveness = undefined;
    next.hasLiveness = true;
    if (event.action === "ended") next.ended = true;
    next.endedAt = prev?.endedAt ?? nextMonotonicEndIso(s);
  }
  if (event.ports !== undefined) {
    next.ports = event.ports;
  } else if (event.action === "ports_changed") {
    // Host omits empty `ports` via `omitempty` when the last listener closes.
    next.ports = [];
  }
  if (event.exit_code !== undefined) next.exit_code = event.exit_code;
  if (event.termination_reason !== undefined) {
    next.termination_reason = event.termination_reason;
  }
  return next;
}

function applyPendingDeltaToProcess(
  base: ProjectBackgroundProcess,
  delta: PendingProcessDelta,
): ProjectBackgroundProcess {
  const running = delta.running ?? base.running;
  const liveness = running
    ? (delta.hasLiveness ? delta.liveness : base.liveness)
    : undefined;
  const endedAt = !running ? (base.ended_at ?? delta.endedAt) : undefined;
  return {
    ...base,
    running,
    liveness,
    ports: delta.ports ?? base.ports,
    ...(endedAt !== undefined ? { ended_at: endedAt } : {}),
    ...(delta.exit_code !== undefined ? { exit_code: delta.exit_code } : {}),
    ...(delta.termination_reason !== undefined
      ? { termination_reason: delta.termination_reason }
      : {}),
  };
}

function applySessionPatchToProcess(
  proc: ProjectBackgroundProcess,
  patch: SessionPatch | undefined,
): ProjectBackgroundProcess {
  if (!patch) return proc;
  let next = proc;
  if (
    patch.session_title !== undefined &&
    patch.session_title !== next.session_title
  ) {
    next = { ...next, session_title: patch.session_title };
  }
  if (
    patch.session_archived !== undefined &&
    patch.session_archived !== next.session_archived
  ) {
    next = { ...next, session_archived: patch.session_archived };
  }
  return next;
}

function compareRunningProcesses(
  a: ProjectBackgroundProcess,
  b: ProjectBackgroundProcess,
): number {
  const byStart = a.started_at.localeCompare(b.started_at);
  if (byStart !== 0) return byStart;
  return a.process_id.localeCompare(b.process_id);
}

function compareEndedProcesses(
  a: ProjectBackgroundProcess,
  b: ProjectBackgroundProcess,
): number {
  const endA = a.ended_at ?? a.started_at;
  const endB = b.ended_at ?? b.started_at;
  const byEnd = endB.localeCompare(endA);
  if (byEnd !== 0) return byEnd;
  const byStart = b.started_at.localeCompare(a.started_at);
  if (byStart !== 0) return byStart;
  return a.process_id.localeCompare(b.process_id);
}

function buildView(projectId: string, s: ProjectState): ProjectBackgroundView {
  const running: ProjectBackgroundProcess[] = [];
  const ended: ProjectBackgroundProcess[] = [];
  for (const proc of s.processes.values()) {
    if (proc.running) {
      running.push(proc);
    } else {
      ended.push(proc);
    }
  }
  running.sort(compareRunningProcesses);
  ended.sort(compareEndedProcesses);

  const groupsBySession = new Map<
    string,
    {
      sessionId: string;
      sessionTitle?: string;
      sessionArchived: boolean;
      processes: ProjectBackgroundProcess[];
    }
  >();
  for (const proc of running) {
    let group = groupsBySession.get(proc.session_id);
    if (!group) {
      group = {
        sessionId: proc.session_id,
        sessionTitle: proc.session_title,
        sessionArchived: proc.session_archived,
        processes: [],
      };
      groupsBySession.set(proc.session_id, group);
    } else {
      if (proc.session_title !== undefined) {
        group.sessionTitle = proc.session_title;
      }
      group.sessionArchived = proc.session_archived;
    }
    group.processes.push(proc);
  }

  return {
    projectId,
    hydrated: s.hydrated,
    loading: s.loading,
    error: s.error,
    runningCount: running.length,
    runningGroups: [...groupsBySession.values()],
    recentlyEnded: ended.slice(0, MAX_RECENTLY_ENDED),
    stoppingIds: new Set(s.stoppingIds),
    stopErrors: new Map(s.stopErrors),
  };
}

function publish(projectId: string): void {
  const current = states.get(projectId);
  if (current) published.set(projectId, buildView(projectId, current));
  else published.delete(projectId);
  bumpViewVersion(value => value + 1);
}

/** Reactive background command state for one project. */
export function projectBackgroundFor(projectId: string): ProjectBackgroundView {
  const id = projectId.trim();
  if (!id) return emptyView("");
  viewVersion();
  return published.get(id) ?? emptyView(id);
}

function applyEventToState(
  projectId: string,
  s: ProjectState,
  event: ProjectBackgroundEvent,
  emitListeners: boolean,
): boolean {
  const procId = (event.process?.process_id ?? event.process_id).trim();
  if (!procId) return false;
  if (event.revision <= (s.revisions.get(procId) ?? s.floor)) return false;
  s.revisions.set(procId, event.revision);
  if (!s.hydrated && event.action === "started") {
    s.preHydrationStartedIds.add(procId);
  }

  const existing = s.processes.get(procId);
  let nextProc: ProjectBackgroundProcess | undefined = event.process;
  if (!nextProc && existing) {
    const liveness = event.running ? (event.liveness ?? existing.liveness) : undefined;
    const ports =
      event.ports !== undefined
        ? event.ports
        : event.action === "ports_changed"
          ? []
          : existing.ports;
    const endedAt =
      !event.running || event.action === "ended"
        ? (existing.ended_at ?? nextMonotonicEndIso(s))
        : existing.ended_at;
    nextProc = {
      ...existing,
      running: event.running,
      liveness,
      ports,
      ...(endedAt !== undefined ? { ended_at: endedAt } : {}),
      ...(event.exit_code !== undefined ? { exit_code: event.exit_code } : {}),
      ...(event.termination_reason !== undefined
        ? { termination_reason: event.termination_reason }
        : {}),
    };
  }
  if (!nextProc) {
    // Buffer disjoint partial updates for processes not yet hydrated, while still
    // notifying live listeners once (never on resyncBuffer replay).
    setBounded(
      s.pendingDeltas,
      procId,
      mergePendingDelta(s.pendingDeltas.get(procId), event, s),
      MAX_PENDING_DELTAS,
    );
    publish(projectId);
    if (emitListeners) {
      for (const listener of projectBackgroundEventListeners) {
        listener(event);
      }
    }
    return emitListeners && event.running && event.action === "started";
  }

  s.pendingDeltas.delete(procId);
  const patched = applySessionPatchToProcess(
    nextProc,
    s.sessionPatches.get(nextProc.session_id),
  );
  s.processes.set(procId, patched);
  if (!patched.running || event.action === "ended") {
    s.stoppingIds.delete(procId);
    s.stopErrors.delete(procId);
  }
  publish(projectId);
  if (emitListeners) {
    for (const listener of projectBackgroundEventListeners) {
      listener(event);
    }
  }
  return false;
}

/** Applies a single `project_background` SSE event with revision reconciliation. */
export function applyProjectBackgroundEvent(
  event: ProjectBackgroundEvent,
  client?: LycaonClient | null,
): void {
  const projectId = event.project_id.trim();
  const procId = (event.process?.process_id ?? event.process_id).trim();
  if (!projectId || !procId) return;
  const s = state(projectId);
  if (s.resyncInFlight) {
    if (s.resyncBuffer.length >= MAX_RESYNC_BUFFER) {
      s.resyncBuffer.shift();
      s.resyncBufferOverflowed = true;
    }
    s.resyncBuffer.push(event);
  }
  const needsHydrate = applyEventToState(projectId, s, event, true);
  if (
    needsHydrate &&
    client &&
    !s.resyncInFlight &&
    !s.hydrateInFlight &&
    event.revision > s.lastHydrateAttemptRevision
  ) {
    s.hydrateInFlight = true;
    s.lastHydrateAttemptRevision = event.revision;
    void resyncProjectBackground(client, projectId).finally(() => {
      if (states.get(projectId) === s) {
        s.hydrateInFlight = false;
      }
    });
  }
}

type ApplySnapshotOptions = {
  allowEpochReset?: boolean;
  forceEpochReset?: boolean;
  fetchedAtPatchSeq?: number;
};

function applySnapshotInternal(
  projectId: string,
  snapshot: ProjectBackgroundProcessListResponse,
  options: ApplySnapshotOptions = {},
): boolean {
  const id = projectId.trim();
  if (!id) return false;
  const s = state(id);

  const isEpochReset =
    s.hydrated &&
    (Boolean(options.forceEpochReset) ||
      (Boolean(options.allowEpochReset) && snapshot.revision < s.floor));

  if (!isEpochReset && s.hydrated && snapshot.revision < s.floor) {
    return false;
  }

  if (isEpochReset) {
    s.revisions.clear();
    s.pendingDeltas.clear();
    s.lastHydrateAttemptRevision = 0;
  }

  const nextProcesses = new Map<string, ProjectBackgroundProcess>();

  for (const raw of snapshot.processes) {
    const existingPatch = s.sessionPatches.get(raw.session_id);
    if (
      existingPatch &&
      options.fetchedAtPatchSeq !== undefined &&
      existingPatch.seq <= options.fetchedAtPatchSeq
    ) {
      // An authoritative host snapshot requested after this patch retires it
      // so later host-side renames during disconnect are not masked.
      s.sessionPatches.delete(raw.session_id);
    }
    const delta = s.pendingDeltas.get(raw.process_id);
    if (delta && delta.maxRevision > snapshot.revision) {
      nextProcesses.set(
        raw.process_id,
        applyPendingDeltaToProcess(raw, delta),
      );
      s.pendingDeltas.delete(raw.process_id);
    } else {
      if (delta) s.pendingDeltas.delete(raw.process_id);
      nextProcesses.set(raw.process_id, raw);
    }
  }

  for (const [procId, revision] of s.revisions) {
    if (revision <= snapshot.revision) {
      s.revisions.delete(procId);
      s.pendingDeltas.delete(procId);
      continue;
    }
    const newer = s.processes.get(procId);
    if (newer) {
      const snapProc = nextProcesses.get(procId);
      const merged: ProjectBackgroundProcess = snapProc
        ? {
            ...newer,
            session_title: snapProc.session_title,
            session_archived: snapProc.session_archived,
          }
        : newer;
      nextProcesses.set(
        procId,
        applySessionPatchToProcess(
          merged,
          s.sessionPatches.get(merged.session_id),
        ),
      );
    }
  }

  for (const [procId, proc] of nextProcesses) {
    nextProcesses.set(
      procId,
      applySessionPatchToProcess(proc, s.sessionPatches.get(proc.session_id)),
    );
  }

  for (const procId of [...s.stoppingIds]) {
    const proc = nextProcesses.get(procId);
    if (!proc || !proc.running) {
      s.stoppingIds.delete(procId);
      s.stopErrors.delete(procId);
    }
  }
  for (const procId of [...s.stopErrors.keys()]) {
    const proc = nextProcesses.get(procId);
    if (!proc || !proc.running) {
      s.stopErrors.delete(procId);
    }
  }

  s.processes = nextProcesses;
  s.floor = snapshot.revision;
  s.hydrated = true;
  s.preHydrationStartedIds.clear();
  s.loading = false;
  s.error = null;
  publish(id);
  return true;
}

/** Merges a snapshot from `GET /v1/projects/{id}/background` with newer live events. */
export function applyProjectBackgroundSnapshot(
  projectId: string,
  snapshot: ProjectBackgroundProcessListResponse,
): void {
  applySnapshotInternal(projectId, snapshot);
}

/**
 * Updates owning chat metadata (`session_title` / `session_archived`) across all
 * background commands for a session in the given project.
 */
export function patchProjectBackgroundSession(
  projectId: string,
  sessionId: string,
  patch: SessionPatch,
): void {
  const id = projectId.trim();
  const sid = sessionId.trim();
  if (!id || !sid) return;
  const s = state(id);
  const prevPatch = s.sessionPatches.get(sid);
  const nextPatch: SessionPatchEntry = {
    ...(prevPatch ?? {}),
    ...(patch.session_title !== undefined
      ? { session_title: patch.session_title }
      : {}),
    ...(patch.session_archived !== undefined
      ? { session_archived: patch.session_archived }
      : {}),
    seq: ++s.patchSeq,
  };
  setBounded(s.sessionPatches, sid, nextPatch, MAX_SESSION_PATCHES);

  let changed = false;
  for (const [procId, proc] of s.processes) {
    if (proc.session_id !== sid) continue;
    const updated = applySessionPatchToProcess(proc, nextPatch);
    if (updated !== proc) {
      s.processes.set(procId, updated);
      changed = true;
    }
  }
  if (changed) publish(id);
}

/**
 * Applies a live `session` SSE event to any background command groups owned by
 * that chat, and refreshes from the host when session metadata may have changed.
 */
export function applyProjectBackgroundSessionEvent(
  event: SessionEvent & { archived?: boolean },
  client?: LycaonClient | null,
): void {
  const projectId = event.project_id.trim();
  const sessionId = event.id.trim();
  if (!projectId || !sessionId) return;

  if (event.title !== undefined || event.archived !== undefined) {
    patchProjectBackgroundSession(projectId, sessionId, {
      ...(event.title !== undefined ? { session_title: event.title } : {}),
      ...(event.archived !== undefined
        ? { session_archived: event.archived }
        : {}),
    });
  }

  const s = states.get(projectId);
  if (!s) return;

  let hasSessionProcesses = false;
  for (const proc of s.processes.values()) {
    if (proc.session_id === sessionId) {
      hasSessionProcesses = true;
      break;
    }
  }
  if (!hasSessionProcesses) return;

  if (client && event.action === SESSION_EVENT_ACTION.UPDATED) {
    void refreshProjectBackgroundMetadata(client, projectId);
  }
}

function beginRead(
  s: ProjectState,
  client: LycaonClient,
  forceFresh = false,
): { hadPriorRead: boolean; fetchedAtPatchSeq: number } {
  const hadPriorRead = !forceFresh && s.activeReads > 0 && s.lastReadClient === client;
  const fetchedAtPatchSeq = hadPriorRead
    ? (s.sharedReadPatchSeq ?? s.patchSeq)
    : s.patchSeq;
  if (!hadPriorRead) {
    s.sharedReadPatchSeq = s.patchSeq;
  }
  s.activeReads += 1;
  s.lastReadClient = client;
  return { hadPriorRead, fetchedAtPatchSeq };
}

function endRead(id: string, s: ProjectState): void {
  if (states.get(id) !== s) return;
  s.activeReads = Math.max(0, s.activeReads - 1);
  if (s.activeReads === 0) {
    s.lastReadClient = null;
    s.sharedReadPatchSeq = null;
  }
}

function clearResyncState(s: ProjectState): void {
  s.resyncInFlight = false;
  s.resyncBuffer = [];
  s.resyncBufferOverflowed = false;
  s.resyncClient = null;
  s.resyncReconnect = false;
  s.resyncReconnectToken = undefined;
  s.resyncStartedWithPriorRead = false;
}

async function refreshProjectBackgroundMetadata(
  client: LycaonClient,
  projectId: string,
): Promise<void> {
  const id = projectId.trim();
  if (!id) return;
  const s = states.get(id);
  if (!s) return;
  const seq = ++s.snapshotSeq;
  const { fetchedAtPatchSeq } = beginRead(s, client);
  try {
    const snapshot = await client.listProjectBackgroundProcesses(id);
    if (states.get(id) !== s || seq < s.lastCommittedSnapshotSeq) {
      return;
    }
    if (applySnapshotInternal(id, snapshot, { fetchedAtPatchSeq })) {
      s.lastCommittedSnapshotSeq = seq;
    }
  } catch {
    // Keep existing rows when a background metadata refresh fails.
  } finally {
    endRead(id, s);
  }
}

type ResyncProjectBackgroundOptions = {
  /** True for a fresh reconnect after transport interruption or host restart. */
  reconnect?: boolean;
  /**
   * Optional identity for a single connection/interruption. Two concurrent
   * reconnect callers share an in-flight read only when they pass the same
   * non-undefined token; otherwise each reconnect starts a fresh read.
   */
  reconnectToken?: unknown;
};

/**
 * Re-syncs a project's background processes from the host. Keeps existing rows
 * visible while loading and arbitrates against concurrent metadata refreshes
 * using a unified snapshot sequence so older resync responses cannot overwrite
 * newer committed snapshots or be misclassified as epoch resets.
 */
export async function resyncProjectBackground(
  client: LycaonClient,
  projectId: string,
  options: ResyncProjectBackgroundOptions = {},
): Promise<void> {
  return resyncProjectBackgroundInternal(client, projectId, options, false);
}

async function resyncProjectBackgroundInternal(
  client: LycaonClient,
  projectId: string,
  options: ResyncProjectBackgroundOptions,
  followUp: boolean,
): Promise<void> {
  const id = projectId.trim();
  if (!id) return;
  const s = state(id);
  const generation = ++s.generation;
  const seq = ++s.snapshotSeq;
  const isReconnect = Boolean(options.reconnect);
  const sameClientResyncInFlight = s.resyncInFlight && s.resyncClient === client;
  const sameReconnectBoundary =
    sameClientResyncInFlight &&
    isReconnect &&
    s.resyncReconnect &&
    options.reconnectToken !== undefined &&
    s.resyncReconnectToken === options.reconnectToken;
  const startFreshReconnectRead =
    isReconnect && (followUp || !sameReconnectBoundary);
  const { hadPriorRead, fetchedAtPatchSeq } = beginRead(
    s,
    client,
    followUp || startFreshReconnectRead,
  );

  if (followUp) {
    s.resyncClient = client;
    s.resyncReconnect = isReconnect;
    s.resyncReconnectToken = options.reconnectToken;
    s.resyncStartedWithPriorRead = false;
  } else if (!sameClientResyncInFlight || startFreshReconnectRead) {
    // Fence replay across client/epoch changes and new reconnect boundaries while
    // retaining buffered events and overflow across overlapping resyncs that
    // share one in-flight GET within the same boundary.
    s.resyncBuffer = [];
    s.resyncBufferOverflowed = false;
    s.resyncClient = client;
    s.resyncReconnect = isReconnect;
    s.resyncReconnectToken = isReconnect ? options.reconnectToken : undefined;
    s.resyncStartedWithPriorRead = startFreshReconnectRead ? false : hadPriorRead;
  }
  s.resyncInFlight = true;
  s.loading = true;
  s.error = null;
  publish(id);
  let readEnded = false;
  const finishRead = () => {
    if (readEnded) return;
    readEnded = true;
    endRead(id, s);
  };
  try {
    const snapshot = await (startFreshReconnectRead
      ? client.listProjectBackgroundProcesses(id, { bypassSharedRead: true })
      : client.listProjectBackgroundProcesses(id));
    finishRead();
    if (states.get(id) !== s || s.generation !== generation) return;
    if (seq < s.lastCommittedSnapshotSeq) {
      clearResyncState(s);
      s.loading = false;
      publish(id);
      return;
    }
    const priorRead = s.resyncStartedWithPriorRead;
    if (isReconnect && priorRead && !followUp) {
      // A reconnect that coalesced onto an older read cannot trust that response
      // as a fresh epoch baseline; issue one bounded fresh follow-up after the
      // prior read retires while retaining intervening live events.
      if (
        applySnapshotInternal(id, snapshot, {
          allowEpochReset: false,
          forceEpochReset: false,
          fetchedAtPatchSeq,
        })
      ) {
        s.lastCommittedSnapshotSeq = seq;
      }
      await resyncProjectBackgroundInternal(client, id, options, true);
      return;
    }
    const buffered = s.resyncBuffer;
    const overflowed = s.resyncBufferOverflowed;
    clearResyncState(s);
    const applied = applySnapshotInternal(id, snapshot, {
      allowEpochReset: !priorRead,
      forceEpochReset: isReconnect && !priorRead,
      fetchedAtPatchSeq,
    });
    if (applied) {
      s.lastCommittedSnapshotSeq = seq;
    } else {
      s.loading = false;
      publish(id);
    }
    for (const ev of buffered) {
      if (ev.revision > snapshot.revision) {
        applyEventToState(id, s, ev, false);
      }
    }
    if (overflowed) {
      void resyncProjectBackgroundInternal(client, id, options, false);
    } else if (!followUp) {
      let missingStartedRev = 0;
      for (const [procId, delta] of s.pendingDeltas) {
        if (delta.running && !s.processes.has(procId) && delta.maxRevision > missingStartedRev) {
          missingStartedRev = delta.maxRevision;
        }
      }
      if (missingStartedRev > s.lastHydrateAttemptRevision) {
        s.lastHydrateAttemptRevision = missingStartedRev;
        void resyncProjectBackgroundInternal(client, id, { reconnect: false }, true);
      }
    }
  } catch (err) {
    finishRead();
    if (states.get(id) !== s || s.generation !== generation) return;
    if (isReconnect && s.resyncStartedWithPriorRead && !followUp) {
      await resyncProjectBackgroundInternal(client, id, options, true);
      return;
    }
    clearResyncState(s);
    s.loading = false;
    s.error = err instanceof Error ? err.message : String(err);
    publish(id);
  } finally {
    finishRead();
  }
}

/** Hydrates the project's background commands if not yet hydrated or loading. */
export function ensureProjectBackgroundHydrated(
  client: LycaonClient | null | undefined,
  projectId: string,
): void {
  const id = projectId.trim();
  if (!client || !id) return;
  const s = state(id);
  if (s.hydrated || s.loading) return;
  void resyncProjectBackground(client, id);
}

/**
 * Requests the host to stop a running background command.
 * Keeps the row in pending-stop state until the host reports the process has
 * ended (`running: false`), and never moves it to Recently ended merely because
 * the stop request was accepted.
 */
export async function stopProjectBackgroundCommand(
  client: LycaonClient,
  projectId: string,
  processId: string,
): Promise<boolean> {
  const id = projectId.trim();
  const procId = processId.trim();
  if (!id || !procId) return false;
  const s = state(id);
  if (s.stoppingIds.has(procId)) return false;

  s.stoppingIds.add(procId);
  s.stopErrors.delete(procId);
  publish(id);

  try {
    const result = await client.stopProjectBackgroundProcess(id, procId);
    if (states.get(id) !== s) return true;
    const current = s.processes.get(procId);
    if (!current || !current.running) {
      s.stoppingIds.delete(procId);
      publish(id);
      return true;
    }
    if (result && result.running === false) {
      s.stoppingIds.delete(procId);
      s.stopErrors.delete(procId);
      publish(id);
      void resyncProjectBackground(client, id);
    }
    return true;
  } catch (err) {
    if (states.get(id) !== s) return false;
    s.stoppingIds.delete(procId);
    const message =
      err instanceof Error && err.message.trim()
        ? err.message.trim()
        : "Could not stop background command.";
    s.stopErrors.set(procId, message);
    publish(id);
    return false;
  }
}

/** Drops background command state for every project other than the active one. */
export function retainProjectBackgroundProject(projectId: string | null): void {
  const keep = projectId?.trim() ?? "";
  let changed = false;
  for (const id of [...states.keys()]) {
    if (id === keep) continue;
    states.delete(id);
    published.delete(id);
    changed = true;
  }
  if (changed) bumpViewVersion(value => value + 1);
}

export function resetProjectBackgroundForTests(): void {
  states.clear();
  published.clear();
  bumpViewVersion(value => value + 1);
}

/** Tooltip and aria-label for a chat row's live background command count. */
export function backgroundRunningLabel(count: number): string {
  return `${count} background command${count === 1 ? "" : "s"} running`;
}

/**
 * Resolves the live background command count for a chat row in `projectId`,
 * combining `project-background-store` updates with the row's `background_running`
 * summary count when the project store has not yet hydrated.
 */
export function sessionRunningBackgroundCount(
  projectId: string | null | undefined,
  sessionId: string | null | undefined,
  fallbackCount?: number,
): number {
  const pid = projectId?.trim() ?? "";
  const sid = sessionId?.trim() ?? "";
  const fallback = Math.max(0, fallbackCount ?? 0);
  if (!pid || !sid) return fallback;
  const view = projectBackgroundFor(pid);
  const liveGroup = view.runningGroups.find((g) => g.sessionId === sid);
  const s = states.get(pid);
  let pendingRunning = 0;
  if (s) {
    for (const [procId, delta] of s.pendingDeltas) {
      if (delta.running && delta.sessionId === sid && !s.processes.has(procId)) {
        pendingRunning += 1;
      }
    }
  }
  const liveCount = (liveGroup?.processes.length ?? 0) + pendingRunning;
  if (view.hydrated) {
    return liveCount;
  }
  const startedBeforeHydrate = s?.preHydrationStartedIds;
  let startedRunning = 0;
  let baselineRunning = 0;
  for (const proc of liveGroup?.processes ?? []) {
    if (startedBeforeHydrate?.has(proc.process_id)) startedRunning += 1;
    else baselineRunning += 1;
  }
  if (s) {
    for (const [procId, delta] of s.pendingDeltas) {
      if (delta.running && delta.sessionId === sid && !s.processes.has(procId)) {
        if (startedBeforeHydrate?.has(procId)) startedRunning += 1;
        else baselineRunning += 1;
      }
    }
  }
  let baselineEnded = 0;
  for (const proc of view.recentlyEnded) {
    if (proc.session_id === sid && !startedBeforeHydrate?.has(proc.process_id)) {
      baselineEnded += 1;
    }
  }
  if (s) {
    for (const [procId, delta] of s.pendingDeltas) {
      if (
        !delta.running &&
        delta.ended &&
        delta.sessionId === sid &&
        !s.processes.has(procId) &&
        !startedBeforeHydrate?.has(procId)
      ) {
        baselineEnded += 1;
      }
    }
  }
  return Math.max(Math.max(0, fallback - baselineEnded), baselineRunning) + startedRunning;
}
