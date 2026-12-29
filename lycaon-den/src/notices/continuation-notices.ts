import type { ActionContinuation, ContinuationNotice } from "../api/types.ts";
import { CLIENT_NOTICES } from "./client-notices.generated.ts";
import { publishSessionHostError, withdrawNotice } from "./notice-store.ts";
import { CONTINUATION_STATE } from "../api/vocab.generated.ts";

// Matches lycaon/internal/events/memory_hub.go ReplayCapacity (4096) for SSE
// replay and buffered deliveryQueue reconciliation within the active boot.
// In-flight bootstrap snapshots are additionally protected by per-fetch causal
// fences (activeFetches) so delayed snapshots never rely on FIFO capacity.
const MAX_RESOLVED_CONTINUATIONS = 4096;

type SnapshotFetchRecord = {
  sessionId: string;
  resolvedDuringFetch: Set<string>;
  invalidated: boolean;
};

export type ContinuationSnapshotFetch = {
  finish: () => void;
};

let hostBoot: { host: string; boot: string } | undefined;
const pending = new Map<string, { project: string; action: ActionContinuation }>();
const resolved = new Set<string>();
const activeFetches = new Map<ContinuationSnapshotFetch, SnapshotFetchRecord>();
const restarted = new Map<string, { project: string; action: ActionContinuation }>();

const current = new Map<string, { revision: number; id?: string; project: string }>();

function recordResolved(continuationId: string, sessionId: string): void {
  resolved.delete(continuationId);
  resolved.add(continuationId);
  while (resolved.size > MAX_RESOLVED_CONTINUATIONS) {
    const oldest = resolved.values().next().value;
    if (oldest === undefined) break;
    resolved.delete(oldest);
  }
  for (const record of activeFetches.values()) {
    if (!record.invalidated && record.sessionId === sessionId) {
      record.resolvedDuringFetch.add(continuationId);
    }
  }
}

function invalidateActiveFetches(): void {
  for (const record of activeFetches.values()) record.invalidated = true;
  activeFetches.clear();
}

export function beginContinuationSnapshotFetch(sessionId: string): ContinuationSnapshotFetch {
  const record: SnapshotFetchRecord = {
    sessionId: sessionId.trim(),
    resolvedDuringFetch: new Set(),
    invalidated: false,
  };
  const handle: ContinuationSnapshotFetch = {
    finish: () => { activeFetches.delete(handle); },
  };
  activeFetches.set(handle, record);
  return handle;
}

export function applyContinuationNotice(project: string, notice: ContinuationNotice): void {
  if (notice.boot_id && hostBoot && notice.boot_id !== hostBoot.boot) return;
  const session = notice.session_id;
  clearRestartNotice(session);
  if ((current.get(session)?.revision ?? 0) >= notice.revision) return;
  current.set(session, { revision: notice.revision, id: notice.continuation_id, project });
  withdrawNotice("coordinator_not_continued", { kind: "session", projectId: project, sessionId: session });
  if (notice.host_error) {
    publishSessionHostError(notice.host_error, project, session);
  }
}

export function currentContinuationId(session: string): string | undefined {
  return current.get(session)?.id ?? restarted.get(session)?.action.continuation_id;
}

export function resetContinuationNotices(): void {
  for (const [sessionId, { project: projectId, id }] of current) {
    if (id) withdrawNotice("coordinator_not_continued", { kind: "session", projectId, sessionId });
  }
  current.clear();
}

export function applyActionContinuation(project: string, action: ActionContinuation): void {
  if (!hostBoot || action.boot_id !== hostBoot.boot) return;
  if (action.state === CONTINUATION_STATE.PENDING) {
    if (resolved.has(action.continuation_id)) return;
    pending.set(action.continuation_id, { project, action });
  } else {
    pending.delete(action.continuation_id);
    recordResolved(action.continuation_id, action.session_id);
    if (action.state === CONTINUATION_STATE.CONTINUED) clearRestartNotice(action.session_id);
  }
}

export function applyBootstrapContinuations(
  project: string,
  continuations: readonly ActionContinuation[],
  fetch?: ContinuationSnapshotFetch,
): void {
  const record = fetch ? activeFetches.get(fetch) : undefined;
  // A fetch registered before a host/boot switch was removed from activeFetches
  // and marked invalidated; ignore stale pending entries from that snapshot.
  const staleFetch = Boolean(fetch && (!record || record.invalidated));
  for (const action of continuations) {
    if (action.state === CONTINUATION_STATE.PENDING) {
      if (staleFetch || record?.resolvedDuringFetch.has(action.continuation_id)) continue;
    }
    applyActionContinuation(project, action);
  }
}

export function noteContinuationHostBoot(host: string, boot?: string): void {
  if (hostBoot && hostBoot.host !== host) {
    resetContinuationNotices();
    pending.clear();
    resolved.clear();
    invalidateActiveFetches();
    for (const session of restarted.keys()) clearRestartNotice(session);
    hostBoot = undefined;
  }
  if (!boot || hostBoot?.boot === boot) return;
  if (hostBoot) {
    resetContinuationNotices();
    const now = new Date().toISOString();
    for (const { project, action } of pending.values()) {
      const result: ActionContinuation = {
        ...action, state: "not_continued", reason: "host_restarted", resolved_at: now,
      };
      restarted.set(action.session_id, { project, action: result });
      const { title, message } = CLIENT_NOTICES.continuation_host_restarted;
      publishSessionHostError({
        code: "coordinator_not_continued",
        title,
        message,
        actions: ["prompt_keep_going"],
      }, project, action.session_id);
    }
    pending.clear();
    resolved.clear();
    invalidateActiveFetches();
  }
  hostBoot = { host, boot };
}

function clearRestartNotice(sessionId: string): void {
  const expired = restarted.get(sessionId);
  if (!expired) return;
  restarted.delete(sessionId);
  withdrawNotice("coordinator_not_continued", { kind: "session", projectId: expired.project, sessionId });
}
