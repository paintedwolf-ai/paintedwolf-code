import type {
  FileBriefingEvent,
  FileBriefingResponse,
  SourceChange,
} from "../../api/types.ts";
import { SOURCE_CHANGE_OP } from "../../api/vocab.generated.ts";
import { briefingTargetIdentity, type FileBriefingTarget } from "./file-briefing-target.ts";

export type LiveFileBriefing = FileBriefingResponse & {
  stale: boolean;
};

type Listener = (
  projectId: string,
  rootId: string,
  path: string,
  briefing: FileBriefingResponse,
) => void;

/** One asked-for file. Checkouts with equal bytes share a briefing, but each has its own disk state. */
type BriefingRequest = {
  projectId: string;
  target: FileBriefingTarget;
  entryKey: string;
  changes: number;
  /** The last disk change no later read has covered; `from` is the source it replaced. */
  disk: { sha256?: string; from?: string } | null;
};

const briefings = new Map<string, FileBriefingResponse>();
const requests = new Map<string, BriefingRequest>();
const MAX_LIVE_BRIEFINGS = 128;
const MAX_LIVE_BRIEFING_REQUESTS = 256;
const listeners = new Set<Listener>();
const resyncListeners = new Set<() => void>();
const statusOrder: Record<FileBriefingResponse["status"], number> = {
  pending: 0,
  preview: 2,
  complete: 2,
  failed: 2,
};

function key(projectId: string, rootId: string, path: string, targetKey: string): string {
  return `${projectId.trim()}\0${rootId.trim()}\0${path.trim()}\0${targetKey.trim()}`;
}

function requestKey(projectId: string, requestIdentity: string): string {
  return `${projectId.trim()}\0${requestIdentity}`;
}

function keepRequest(id: string, request: BriefingRequest): void {
  requests.delete(id);
  requests.set(id, request);
  while (requests.size > MAX_LIVE_BRIEFING_REQUESTS) {
    const oldest = requests.keys().next().value;
    if (oldest === undefined) break;
    requests.delete(oldest);
  }
}

function withDiskState(request: BriefingRequest, briefing: FileBriefingResponse): LiveFileBriefing {
  const { disk } = request;
  const replaced = disk?.sha256 !== undefined ? disk.sha256 !== briefing.source_sha256 : disk?.from === briefing.source_sha256;
  return { ...briefing, stale: disk !== null && replaced };
}

function notify(
  projectId: string,
  rootId: string,
  path: string,
  briefing: FileBriefingResponse,
): void {
  for (const listener of listeners) {
    listener(projectId, rootId, path, briefing);
  }
}

function storeBriefing(entryKey: string, briefing: FileBriefingResponse): void {
  briefings.delete(entryKey);
  briefings.set(entryKey, briefing);
  while (briefings.size > MAX_LIVE_BRIEFINGS) {
    const entries = [...briefings];
    const evicted =
      entries.find(([, candidate]) => candidate.status !== "pending") ?? entries[0];
    if (!evicted) break;
    briefings.delete(evicted[0]);
    for (const [id, request] of requests) {
      if (request.entryKey === evicted[0]) requests.delete(id);
    }
  }
}

function acceptsUpdate(
  prior: FileBriefingResponse | undefined,
  attemptId: string,
  sourceSHA256: string,
  status: FileBriefingResponse["status"],
  updatedAt: string,
  snapshot: boolean,
): boolean {
  if (!prior) return true;
  const priorTime = Date.parse(prior.updated_at);
  const nextTime = Date.parse(updatedAt);
  if (prior.attempt_id !== attemptId) {
    if (!snapshot && status !== "pending") return false;
    return nextTime > priorTime;
  }
  if (nextTime !== priorTime) return nextTime > priorTime;
  if (prior.source_sha256 !== sourceSHA256) return true;
  return statusOrder[status] >= statusOrder[prior.status];
}

export function getLiveFileBriefing(
  projectId: string,
  target: FileBriefingTarget,
): LiveFileBriefing | null {
  const id = requestKey(projectId, briefingTargetIdentity(target));
  const request = requests.get(id);
  const briefing = request && briefings.get(request.entryKey);
  if (!request || !briefing) return null;
  keepRequest(id, request);
  storeBriefing(request.entryKey, briefing);
  return withDiskState(request, briefing);
}

/** Starts a read. Its answer covers every disk change seen before this call. */
export function beginFileBriefingRead(
  projectId: string,
  target: FileBriefingTarget,
): (response: FileBriefingResponse) => LiveFileBriefing {
  const pid = projectId.trim();
  const id = requestKey(pid, briefingTargetIdentity(target));
  const prior = requests.get(id);
  const changesAtStart = prior?.changes ?? 0;
  keepRequest(id, { projectId: pid, entryKey: "", changes: 0, disk: null, ...prior, target });
  return (response) => {
    const request = requests.get(id);
    const entryKey = key(pid, response.root_id, response.path, response.target_key);
    const covered = request?.changes === changesAtStart;
    const next: BriefingRequest = {
      projectId: pid, target, entryKey,
      changes: request?.changes ?? 0,
      disk: covered ? null : request?.disk ?? null,
    };
    keepRequest(id, next);
    const known = briefings.get(entryKey);
    if (
      known &&
      !acceptsUpdate(
        known,
        response.attempt_id,
        response.source_sha256,
        response.status,
        response.updated_at,
        true,
      )
    ) {
      return withDiskState(next, known);
    }
    storeBriefing(entryKey, response);
    notify(pid, response.root_id, response.path, response);
    return withDiskState(next, response);
  };
}

export function applyFileBriefingEvent(event: FileBriefingEvent): void {
  const projectId = event.project_id.trim();
  const rootId = event.root_id.trim();
  const path = event.path.trim();
  if (!projectId || !rootId || !path) return;
  const entryKey = key(projectId, rootId, path, event.target_key);
  const prior = briefings.get(entryKey);
  if (!acceptsUpdate(
    prior,
    event.attempt_id,
    event.source_sha256,
    event.status,
    event.updated_at,
    false,
  )) return;
  const preview = event.preview ?? prior?.preview;
  if (!preview) return;
  const sameSource = prior?.source_sha256 === event.source_sha256;
  const sameAttempt = prior?.attempt_id === event.attempt_id;
  const sameRevision = sameAttempt && sameSource;
  const sections = event.sections ?? (sameRevision ? prior?.sections : undefined) ?? [];
  const fallbackText = event.fallback_text;
  const next: FileBriefingResponse = {
    target_key: event.target_key,
    attempt_id: event.attempt_id,
    root_id: rootId,
    path,
    presentation: event.presentation,
    source_sha256: event.source_sha256,
    status: event.status,
    preview,
    locations:
      event.locations ?? (sameRevision ? prior?.locations : undefined) ?? [],
    sections,
    fallback_text: fallbackText,
    truncated: event.truncated,
    error: event.error,
    updated_at: event.updated_at,
    ...(event.evidence_ref ? { evidence_ref: event.evidence_ref } : {}),
  };
  storeBriefing(entryKey, next);
  notify(projectId, rootId, path, next);
}

export function markFileBriefingSourceChanged(
  projectId: string,
  event: SourceChange,
  workspaceId?: string,
): void {
  const id = projectId.trim();
  if (!id || !event.root_id) return;
  markBriefingPathChanged(id, event.root_id, event.path, workspaceId, event.after_sha256);
  if (event.from_path && event.op === SOURCE_CHANGE_OP.RENAME) {
    markBriefingPathChanged(id, event.from_root_id ?? event.root_id, event.from_path, workspaceId);
  }
}

function markBriefingPathChanged(
  projectId: string,
  rootId: string,
  path: string,
  workspaceId?: string,
  afterSHA256?: string,
): void {
  const changed = new Set<string>();
  for (const request of requests.values()) {
    const { target } = request;
    if (request.projectId !== projectId || target.root_id !== rootId || target.path !== path || target.presentation !== "current") continue;
    // A worker's own copy and another checkout keep their bytes.
    if (target.workspace_key) continue;
    if (workspaceId && target.workspace_id && target.workspace_id !== workspaceId) continue;
    request.changes += 1;
    request.disk = { sha256: afterSHA256, from: briefings.get(request.entryKey)?.source_sha256 };
    changed.add(request.entryKey);
  }
  for (const entryKey of changed) {
    const briefing = briefings.get(entryKey);
    if (briefing) notify(projectId, rootId, path, briefing);
  }
}

export function subscribeFileBriefings(listener: Listener): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

export function subscribeFileBriefingResync(listener: () => void): () => void {
  resyncListeners.add(listener);
  return () => resyncListeners.delete(listener);
}

export function requestFileBriefingResync(): void {
  for (const listener of resyncListeners) listener();
}

export function clearFileBriefingLive(): void {
  briefings.clear();
  requests.clear();
}

export function resetFileBriefingLiveForTest(): void {
  clearFileBriefingLive();
  listeners.clear();
  resyncListeners.clear();
}
