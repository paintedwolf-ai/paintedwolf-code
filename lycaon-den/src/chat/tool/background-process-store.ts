import type { LycaonClient } from "../../api/client.ts";
import type {
  BackgroundProcessActivity,
  BackgroundProcessEvent,
  BackgroundProcessOutput,
  BackgroundProcessTerminationReason,
  JobLiveness,
} from "../../api/types.ts";
import { ByteCache } from "../../utils/byte-cache.ts";

export type BackgroundProcessSnapshot = {
  processId: string;
  sessionId: string;
  running: boolean;
  liveness?: JobLiveness;
  exitCode?: number;
  activity?: BackgroundProcessActivity;
  terminationReason?: BackgroundProcessTerminationReason;
  truncated?: boolean;
  text: string;
};
type ProcessStatus = Omit<BackgroundProcessSnapshot, "text">;
type Interest = { sessionId?: string; processId?: string; statusOnly?: boolean };
const snapshots = new Map<string, ProcessStatus>();
const recordedAppQuitReasons = new Map<string, BackgroundProcessTerminationReason>();
const textCache = new ByteCache<string, string>(4 * 1024 * 1024, 512);
const hydratedSessions = new Set<string>();
let observationSeq = 0;
const sessionHydratedReadSeq = new Map<string, number>();
const firstObservedMissingSeq = new Map<string, number>();
const reconcileScheduledSessions = new Set<string>();
const sessionRecency = new Map<string, true>();
const refreshTokens = new Map<string, { changed: boolean }>();
const listeners = new Map<() => void, (() => Interest) | undefined>();
const preparing = new Map<string, Promise<void>>();
let connectedClient: () => LycaonClient | null = () => null;
const BACKGROUND_PROCESS_SESSION_CAP = 64;
const MAX_BACKGROUND_TEXT_CHARS = 8192;

/** The connection supplies its client here; importing the connection would close an import cycle. */
export function registerBackgroundProcessClient(source: () => LycaonClient | null): void {
  connectedClient = source;
}

function capText(text: string): string {
  if (text.length <= MAX_BACKGROUND_TEXT_CHARS) return text;
  let first = text.length - MAX_BACKGROUND_TEXT_CHARS;
  const code = text.charCodeAt(first);
  if (code >= 0xdc00 && code <= 0xdfff) first++;
  return text.slice(first);
}
function rememberText(id: string, text: string): void {
  const retained = capText(text);
  textCache.set(id, retained, 2 * (id.length + retained.length) + 64);
}
function touchSession(sessionId: string): void {
  sessionRecency.delete(sessionId); sessionRecency.set(sessionId, true);
  while (sessionRecency.size > BACKGROUND_PROCESS_SESSION_CAP) {
    const oldest = sessionRecency.keys().next().value;
    if (oldest === undefined) break;
    evictSession(oldest);
  }
}
function evictSession(sessionId: string): void {
  for (const id of preparing.keys()) if (id.startsWith(`${sessionId}:`)) preparing.delete(id);
  for (const id of recordedAppQuitReasons.keys()) if (id.startsWith(`${sessionId}:`)) recordedAppQuitReasons.delete(id);
  for (const id of firstObservedMissingSeq.keys()) if (id.startsWith(`${sessionId}:`)) firstObservedMissingSeq.delete(id);
  for (const [id, snap] of snapshots) if (snap.sessionId === sessionId) { snapshots.delete(id); textCache.delete(id); }
  hydratedSessions.delete(sessionId); sessionHydratedReadSeq.delete(sessionId); reconcileScheduledSessions.delete(sessionId); sessionRecency.delete(sessionId); refreshTokens.delete(sessionId);
}
function key(sessionId: string, processId: string): string { return `${sessionId}:${processId}`; }
function notify(sessionId: string, processId?: string, statusChanged = true): void {
  for (const [listener, interest] of listeners) {
    const scope = interest?.();
    if (scope?.sessionId && scope.sessionId !== sessionId) continue;
    if (processId && scope?.processId && scope.processId !== processId) continue;
    if (scope?.statusOnly && !statusChanged) continue;
    listener();
  }
}
export function applyBackgroundProcessEvent(ev: BackgroundProcessEvent): void {
  const sessionId = ev.session_id?.trim(); const processId = ev.process_id?.trim();
  if (!sessionId || !processId) return;
  const refresh = refreshTokens.get(sessionId); if (refresh) refresh.changed = true;
  const id = key(sessionId, processId); const prev = snapshots.get(id);
  firstObservedMissingSeq.delete(id);
  const cached = textCache.get(id);
  const isMetadataOnly = ev.stream === "exit" || ev.stream === "status";
  let textLength = 0;
  if (!isMetadataOnly) {
    const text = ev.reset ? (ev.text ?? "") : (cached ?? "") + (ev.text ?? "");
    rememberText(id, text);
    textLength = text.length;
  }
  const liveness = ev.running ? (ev.liveness ?? prev?.liveness) : undefined;
  const terminationReason = ev.running ? undefined : (ev.termination_reason ?? prev?.terminationReason);
  const activity = ev.running ? undefined : (ev.activity ?? prev?.activity);
  if (ev.running) recordedAppQuitReasons.delete(id);
  else if (terminationReason === "app_quit") recordedAppQuitReasons.set(id, terminationReason);
  snapshots.set(id, {
    processId,
    sessionId,
    running: ev.running,
    ...(liveness ? { liveness } : {}),
    exitCode: ev.exit_code ?? prev?.exitCode,
    ...(activity ? { activity } : {}),
    ...(terminationReason ? { terminationReason } : {}),
    truncated: textLength > MAX_BACKGROUND_TEXT_CHARS || ev.truncated || prev?.truncated,
  });
  touchSession(sessionId);
  notify(
    sessionId,
    processId,
    !prev ||
      prev.running !== ev.running ||
      prev.liveness !== liveness ||
      (ev.exit_code !== undefined && prev.exitCode !== ev.exit_code) ||
      prev.terminationReason !== terminationReason ||
      prev.activity?.state !== activity?.state || prev.activity?.outcome !== activity?.outcome,
  );
}
type BackgroundProcessSnapshotClient = Pick<LycaonClient, "listSessionBackgroundProcesses" | "getSessionBackgroundProcessOutput">;

/** Status and prepared output arrive together, without one fetch per process. */
export async function refreshBackgroundProcessSnapshots(client: BackgroundProcessSnapshotClient, sessionId: string): Promise<void> {
  const sid = sessionId.trim(); if (!sid) return;
  const token = { changed: false }; refreshTokens.set(sid, token);
  try {
    while (refreshTokens.get(sid) === token) {
      token.changed = false;
      const readStartedSeq = ++observationSeq;
      const processes = await client.listSessionBackgroundProcesses(sid);
      if (refreshTokens.get(sid) !== token) return;
      if (token.changed) continue;
      applyBackgroundProcessOutputs(
        sid,
        processes.map((process) => {
          const base = process.output ?? {
            process_id: process.process_id,
            running: process.running,
            liveness: process.liveness,
            exit_code: process.exit_code,
            chunks: [],
          };
          const reason = base.termination_reason ?? process.termination_reason;
          return { ...base, liveness: base.liveness ?? process.liveness, termination_reason: reason, activity: base.activity ?? process.activity };
        }),
        readStartedSeq,
      );
      return;
    }
  } finally { if (refreshTokens.get(sid) === token) refreshTokens.delete(sid); }
}

function applyOutput(sessionId: string, output: BackgroundProcessOutput): void {
  const processId = output.process_id?.trim();
  if (!processId) return;
  const id = key(sessionId, processId);
  firstObservedMissingSeq.delete(id);
  const chunks = output.chunks ?? [];
  const text = chunks.map(chunk => chunk.text ?? "").join("");
  const liveness = output.running ? output.liveness : undefined;
  const terminationReason = output.running ? undefined : output.termination_reason;
  if (output.running) recordedAppQuitReasons.delete(id);
  else if (terminationReason === "app_quit") recordedAppQuitReasons.set(id, terminationReason);
  snapshots.set(id, {
    processId,
    sessionId,
    running: output.running,
    ...(liveness ? { liveness } : {}),
    exitCode: output.exit_code,
    ...(!output.running && output.activity ? { activity: output.activity } : {}),
    ...(terminationReason ? { terminationReason } : {}),
    truncated: output.truncated || text.length > MAX_BACKGROUND_TEXT_CHARS,
  });
  rememberText(id, text);
}
/** Replace a session's process mirror from its authoritative snapshot. */
export function applyBackgroundProcessOutputs(
  sessionId: string,
  outputs: readonly BackgroundProcessOutput[] | null | undefined,
  readStartedSeq = ++observationSeq,
): void {
  const sid = sessionId.trim(); if (!sid) return;
  const list = outputs ?? [];
  refreshTokens.delete(sid);
  for (const id of preparing.keys()) if (id.startsWith(`${sid}:`)) preparing.delete(id);
  const visible = new Set(list.flatMap(output => output?.process_id?.trim() ? [key(sid, output.process_id.trim())] : []));
  for (const [id, snapshot] of snapshots) {
    if (snapshot.sessionId === sid && !visible.has(id)) {
      snapshots.delete(id);
      textCache.delete(id);
      firstObservedMissingSeq.set(id, readStartedSeq - 1);
    }
  }
  for (const output of list) if (output) applyOutput(sid, output);
  hydratedSessions.add(sid);
  sessionHydratedReadSeq.set(sid, Math.max(sessionHydratedReadSeq.get(sid) ?? 0, readStartedSeq));
  touchSession(sid); notify(sid);
}
/** Prepare a nearby card's bounded output; reject a response overtaken by events or snapshots. */
export function prepareBackgroundProcessOutput(client: BackgroundProcessSnapshotClient, sessionId: string, processId: string): Promise<void> {
  const sid = sessionId.trim(); const pid = processId.trim();
  if (!sid || !pid) return Promise.resolve();
  const id = key(sid, pid); const before = snapshots.get(id);
  if (before && textCache.get(id) !== undefined) return Promise.resolve();
  const pending = preparing.get(id); if (pending) return pending;
  const request = client.getSessionBackgroundProcessOutput(sid, pid).then(output => {
    if (preparing.get(id) !== request || snapshots.get(id) !== before) return;
    applyOutput(sid, output); touchSession(sid); notify(sid, pid);
  }).finally(() => { if (preparing.get(id) === request) preparing.delete(id); });
  preparing.set(id, request);
  return request;
}
/** Missing text may still be loading or have been evicted independently of status. */
export function getBackgroundProcessText(sessionId: string, processId: string): string | undefined {
  return textCache.get(key(sessionId, processId));
}
export function getBackgroundProcessSnapshot(sessionId: string, processId: string): BackgroundProcessSnapshot | undefined {
  const id = key(sessionId, processId); const status = snapshots.get(id);
  return status ? { ...status, text: textCache.get(id) ?? "" } : undefined;
}
export function getRecordedBackgroundTerminationReason(
  sessionId: string,
  processId: string,
): BackgroundProcessTerminationReason | undefined {
  return recordedAppQuitReasons.get(key(sessionId.trim(), processId.trim()));
}
export function hasHydratedBackgroundProcesses(sessionId: string): boolean { return hydratedSessions.has(sessionId.trim()); }

/**
 * Returns true only when a hydration read that began AFTER this missing handle
 * was first observed omitted it. A brand-new command whose chat entry arrives
 * before its start event stays running until a later read or event settles it.
 * When an entry without a snapshot is first seen after an earlier hydration
 * read, schedules one coalesced session read for all entries seen together so
 * old evicted entries settle as completed without waiting for a reconnect.
 */
export function isBackgroundProcessAbsentAfterRead(sessionId: string, processId: string): boolean {
  const sid = sessionId.trim();
  const pid = processId.trim();
  if (!sid || !pid) return false;
  const id = key(sid, pid);
  if (snapshots.has(id)) return false;
  let observed = firstObservedMissingSeq.get(id);
  const firstSeen = observed === undefined;
  if (observed === undefined) {
    observed = ++observationSeq;
    firstObservedMissingSeq.set(id, observed);
  }
  const hydratedAt = sessionHydratedReadSeq.get(sid);
  if (hydratedAt !== undefined && hydratedAt > observed) return true;
  if (firstSeen && hydratedAt !== undefined && hydratedAt < observed && !reconcileScheduledSessions.has(sid)) {
    reconcileScheduledSessions.add(sid);
    queueMicrotask(() => {
      reconcileScheduledSessions.delete(sid);
      const client = connectedClient();
      if (!client || !hydratedSessions.has(sid)) return;
      void refreshBackgroundProcessSnapshots(client, sid).catch(() => undefined);
    });
  }
  return false;
}
export function subscribeBackgroundProcessStore(listener: () => void, interest?: () => Interest): () => void {
  listeners.set(listener, interest); return () => { listeners.delete(listener); };
}
export function forgetBackgroundProcessSession(sessionId: string): void {
  const sid = sessionId.trim(); if (!sid) return;
  evictSession(sid); notify(sid);
}
export function resetBackgroundProcessStoreForTests(): void {
  snapshots.clear(); recordedAppQuitReasons.clear(); textCache.clear(); hydratedSessions.clear(); sessionHydratedReadSeq.clear(); firstObservedMissingSeq.clear(); reconcileScheduledSessions.clear(); observationSeq = 0; sessionRecency.clear(); refreshTokens.clear(); preparing.clear(); listeners.clear();
}
