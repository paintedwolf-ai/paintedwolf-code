import type { LycaonClient } from "../../api/client.ts";
import type { Message, WorkerTask, SessionTranscriptPage } from "../../api/types.ts";
import { retainedValueBytes } from "../../utils/byte-cache.ts";
import type { TranscriptWindow } from "../transcript/layout/transcript-window.ts";
import {
  workerOverlayOpen,
  workerShowsAcceptedBranchEdits,
} from "./worker-branch-model.ts";
import { taskJobIdFromToolMessage } from "../task/task-result-model.ts";
import { findSessionWorker, matchesWorkerIdentity, workerJobRef } from "./worker-identity.ts";
import { isWorkerStatusExecuting } from "../../api/vocab-groups.generated.ts";
import { MESSAGE_ROLE } from "../../api/vocab.generated.ts";

/** One worker's resident child session: a live tail plus older pages, rows materialized in Ord order. */
export type WorkerTranscript = {
  window: TranscriptWindow;
  rows: Message[];
  /** A durable tail page has been installed since this entry was created or restored. */
  hydrated: boolean;
};

/** Resident worker transcripts keyed by child session (`workerTranscriptKey`). */
export type WorkerTranscriptCache = Readonly<Record<string, WorkerTranscript>>;

/** Activity is the worker's whole child session, so every round shares one transcript. */
export function workerTranscriptKey(worker: Pick<WorkerTask, "child_session_id">): string | undefined {
  return worker.child_session_id?.trim() || undefined;
}

/** Drop the transcripts of `dropped` workers' child sessions that no `kept` worker holds. */
export function dropWorkerTranscripts(
  cache: Record<string, WorkerTranscript>,
  dropped: readonly WorkerTask[],
  kept: readonly WorkerTask[],
): void {
  const held = new Set(kept.map(workerTranscriptKey));
  for (const worker of dropped) {
    const key = workerTranscriptKey(worker);
    if (key && !held.has(key)) delete cache[key];
  }
}

function cachedTranscript(cache: WorkerTranscriptCache, worker: WorkerTask): WorkerTranscript | undefined {
  const key = workerTranscriptKey(worker);
  return key ? cache[key] : undefined;
}

/** Evict least recently touched transcripts beyond this many bytes or entries. */
const WORKER_TRANSCRIPT_CACHE_BYTES = 8 * 1024 * 1024;
const WORKER_TRANSCRIPT_CACHE_ENTRIES = 32;

/** Recency and open readers decide which cached worker transcripts stay resident. */
export class WorkerTranscriptRetention {
  private readonly recent = new Map<string, true>();
  private readonly readers = new Map<string, number>();

  retain(key: string): () => void {
    this.readers.set(key, (this.readers.get(key) ?? 0) + 1);
    let released = false;
    return () => {
      if (released) return;
      released = true;
      const remaining = (this.readers.get(key) ?? 1) - 1;
      if (remaining > 0) this.readers.set(key, remaining);
      else this.readers.delete(key);
    };
  }

  /** Ids to evict after `touched` changed, least recently touched first. */
  evictions(cache: WorkerTranscriptCache, touched: string): string[] {
    this.recent.delete(touched);
    this.recent.set(touched, true);
    for (const id of Object.keys(cache)) if (!this.recent.has(id)) this.recent.set(id, true);
    const sizes = new Map(
      Object.entries(cache).map(([id, entry]) => [
        id,
        entry.rows.reduce((total, row) => total + workerRowBytes(row), 0),
      ]),
    );
    let bytes = [...sizes.values()].reduce((sum, size) => sum + size, 0);
    let count = sizes.size;
    const evicted: string[] = [];
    for (const id of [...this.recent.keys()]) {
      const size = sizes.get(id);
      if (size === undefined) {
        this.recent.delete(id);
        continue;
      }
      if (bytes <= WORKER_TRANSCRIPT_CACHE_BYTES && count <= WORKER_TRANSCRIPT_CACHE_ENTRIES) break;
      if (id === touched || this.readers.has(id)) continue;
      bytes -= size;
      count--;
      evicted.push(id);
      this.recent.delete(id);
    }
    return evicted;
  }
}

const rowSizes = new WeakMap<Message, number>();
function workerRowBytes(row: Message): number {
  let size = rowSizes.get(row);
  if (size === undefined) {
    size = retainedValueBytes(row);
    rowSizes.set(row, size);
  }
  return size;
}

export function latestWorkerForChildSession(
  workers: readonly WorkerTask[],
  childSessionId: string,
): WorkerTask | undefined {
  const sid = childSessionId.trim();
  if (!sid) return undefined;
  let latest: WorkerTask | undefined;
  for (const worker of workers) {
    if (worker.child_session_id?.trim() !== sid) continue;
    if (
      !latest ||
      worker.created_at > latest.created_at ||
      (worker.created_at === latest.created_at && worker.id > latest.id)
    ) {
      latest = worker;
    }
  }
  return latest;
}

/** Cold-cache schedule key independent of status-only updates. */
export function workersColdCacheRevision(
  parentMessages: readonly Message[],
  workers: readonly WorkerTask[],
  cache: WorkerTranscriptCache,
  selectedWorkerId?: string | null,
): string {
  const cold = workersNeedingTranscriptHydrate(
    parentMessages,
    workers,
    cache,
    { selectedWorkerId },
  )
    .map((w) => w.id)
    .sort()
    .join(",");
  const selected = selectedWorkerId?.trim();
  if (!selected) return cold;
  const row = findSessionWorker(workers, workerJobRef(selected));
  const progress =
    row && !cachedTranscript(cache, row)?.rows.length
      ? `${row.status}\0${row.tool_loops_used ?? 0}\0${row.child_session_id ?? ""}`
      : "";
  return `${selected}\0${progress}\0${cold}`;
}

/**
 * The newest durable page of the worker's child session, or undefined while the
 * host cannot answer. The session belongs to one worker record (unique
 * `workers.child_session_id`; every round's job runs in it), so it is read
 * whole: a job filter would hide the worker's earlier rounds.
 */
export async function fetchWorkerTranscriptTail(
  client: LycaonClient,
  worker: WorkerTask,
): Promise<SessionTranscriptPage | undefined> {
  const childId = workerTranscriptKey(worker);
  if (!childId) return undefined;
  try {
    return await client.listSessionMessages(childId);
  } catch {
    return undefined;
  }
}

function workersReferencedInParentMessages(
  parentMessages: readonly Message[],
  workers: readonly WorkerTask[],
): WorkerTask[] {
  const jobIds = new Set<string>();
  const recordIds = new Set<string>();
  const childSessionIds = new Set<string>();
  for (const msg of parentMessages) {
    const summaryJob = msg.worker_summary?.worker_id?.trim();
    if (summaryJob) jobIds.add(summaryJob);
    const recordId = msg.worker_summary?.worker_record_id?.trim();
    if (recordId) recordIds.add(recordId);
    if (msg.role === MESSAGE_ROLE.TOOL) {
      const jobId = taskJobIdFromToolMessage(msg);
      if (jobId) jobIds.add(jobId);
      const childId = msg.tool_result?.dispatch?.child_session_id?.trim();
      if (childId) childSessionIds.add(childId);
    }
  }
  const refs = { jobIds, recordIds, childSessionIds };
  return workers.filter((w) => matchesWorkerIdentity(w, refs));
}

export function inflightWorkerPrefetchTargets(
  workers: readonly WorkerTask[],
): WorkerTask[] {
  return workers.filter(
    (worker) => isWorkerStatusExecuting(worker.status) || workerOverlayOpen(worker),
  );
}

export function parentReferencedWorkerPrefetchTargets(
  parentMessages: readonly Message[],
  workers: readonly WorkerTask[],
  cache: WorkerTranscriptCache,
): WorkerTask[] {
  const picks: WorkerTask[] = [];
  for (const worker of workersReferencedInParentMessages(parentMessages, workers)) {
    if (!workerShowsAcceptedBranchEdits(worker)) continue;
    const entry = cachedTranscript(cache, worker);
    if (entry?.hydrated || entry?.rows.length) continue;
    picks.push(worker);
  }
  return picks;
}

function workerNeedsChildTranscriptHydrate(
  worker: WorkerTask,
  cache: WorkerTranscriptCache,
): boolean {
  return Boolean(workerTranscriptKey(worker) && !cachedTranscript(cache, worker)?.hydrated);
}

export function workersNeedingTranscriptHydrate(
  parentMessages: readonly Message[],
  workers: readonly WorkerTask[],
  cache: WorkerTranscriptCache,
  opts?: { selectedWorkerId?: string | null },
): WorkerTask[] {
  const byId = new Map<string, WorkerTask>();
  const selected = opts?.selectedWorkerId?.trim();

  if (selected) {
    const row = findSessionWorker(workers, workerJobRef(selected));
    if (row && workerNeedsChildTranscriptHydrate(row, cache)) {
      byId.set(row.id, row);
    }
  }

  for (const worker of inflightWorkerPrefetchTargets(workers)) {
    if (workerNeedsChildTranscriptHydrate(worker, cache)) {
      byId.set(worker.id, worker);
    }
  }

  for (const worker of parentReferencedWorkerPrefetchTargets(
    parentMessages,
    workers,
    cache,
  )) {
    byId.set(worker.id, worker);
  }

  if (selected) {
    const row = findSessionWorker(workers, workerJobRef(selected));
    const first = row ? byId.get(row.id) : byId.get(selected);
    if (first) {
      byId.delete(first.id);
      return [first, ...byId.values()];
    }
  }
  return [...byId.values()];
}

export async function hydrateWorkerTranscripts(
  client: LycaonClient,
  parentMessages: readonly Message[],
  workers: readonly WorkerTask[],
  cache: WorkerTranscriptCache,
  onLoaded: (childSessionId: string, page: SessionTranscriptPage) => void,
  opts?: { selectedWorkerId?: string | null; limit?: number },
): Promise<void> {
  const picks = workersNeedingTranscriptHydrate(
    parentMessages,
    workers,
    cache,
    { selectedWorkerId: opts?.selectedWorkerId },
  ).slice(0, opts?.limit ?? 8);
  const sessions = new Map<string, WorkerTask>();
  for (const worker of picks) {
    const key = workerTranscriptKey(worker);
    if (key && !sessions.has(key)) sessions.set(key, worker);
  }
  await Promise.all(
    [...sessions].map(async ([key, worker]) => {
      const page = await fetchWorkerTranscriptTail(client, worker);
      if (page) onLoaded(key, page);
    }),
  );
}
