import type { WorkerTask } from "../../api/types.ts";

function workerIdentityKey(worker: WorkerTask): string {
  const rec = worker.worker_record_id?.trim();
  if (rec) return `rec:${rec}`;
  return `job:${worker.id.trim()}`;
}

function sameWorkerIdentity(a: WorkerTask, b: WorkerTask): boolean {
  return workerIdentityKey(a) === workerIdentityKey(b);
}

function compareWorkerRounds(a: WorkerTask, b: WorkerTask): number {
  const ar = a.round ?? 0;
  const br = b.round ?? 0;
  if (ar !== br) return ar - br;
  const at = Date.parse(a.created_at);
  const bt = Date.parse(b.created_at);
  if (!Number.isNaN(at) && !Number.isNaN(bt) && at !== bt) return at - bt;
  return a.id.localeCompare(b.id);
}

function mergeWorkerRoundGroup(group: WorkerTask[]): WorkerTask {
  if (group.length === 1) return group[0]!;
  const ordered = [...group].sort(compareWorkerRounds);
  const latest = ordered[ordered.length - 1]!;
  let recordId = latest.worker_record_id?.trim() || undefined;
  let workerName = latest.worker_name?.trim() || undefined;
  let parentWorkerName = latest.parent_worker_name?.trim() || undefined;
  let childSessionId = latest.child_session_id?.trim() || undefined;
  let parentSessionId = latest.parent_session_id?.trim() || undefined;
  let projectId = latest.project_id?.trim() || undefined;
  let brief = latest.brief?.trim() || undefined;
  let loopsUsed = latest.tool_loops_used;
  let callsUsed = latest.tool_calls_used;

  for (let i = ordered.length - 2; i >= 0; i--) {
    const row = ordered[i]!;
    if (!recordId && row.worker_record_id?.trim()) recordId = row.worker_record_id.trim();
    if (!workerName && row.worker_name?.trim()) workerName = row.worker_name.trim();
    if (!parentWorkerName && row.parent_worker_name?.trim()) parentWorkerName = row.parent_worker_name.trim();
    if (!childSessionId && row.child_session_id?.trim()) childSessionId = row.child_session_id.trim();
    if (!parentSessionId && row.parent_session_id?.trim()) parentSessionId = row.parent_session_id.trim();
    if (!projectId && row.project_id?.trim()) projectId = row.project_id.trim();
    if (!brief && row.brief?.trim()) brief = row.brief.trim();
    if (row.tool_loops_used != null) {
      loopsUsed = Math.max(loopsUsed ?? 0, row.tool_loops_used);
    }
    if (row.tool_calls_used != null) {
      callsUsed = Math.max(callsUsed ?? 0, row.tool_calls_used);
    }
  }

  return {
    ...latest,
    worker_record_id: recordId,
    worker_name: workerName,
    parent_worker_name: parentWorkerName,
    child_session_id: childSessionId,
    parent_session_id: parentSessionId,
    project_id: projectId,
    brief,
    tool_loops_used: loopsUsed,
    tool_calls_used: callsUsed,
  };
}

/** Collapse multi-round job rows into one canonical row per worker_record_id (or job ID). */
export function collapseWorkersByIdentity(
  workers: readonly WorkerTask[],
): WorkerTask[] {
  if (workers.length <= 1) return [...workers];
  const groups = new Map<string, WorkerTask[]>();
  for (const row of workers) {
    const key = workerIdentityKey(row);
    const group = groups.get(key);
    if (group) group.push(row);
    else groups.set(key, [row]);
  }
  return [...groups.values()].map(mergeWorkerRoundGroup);
}

/**
 * Typed worker references. Each kind is compared only with the worker field of
 * the same kind, in precedence order: job ID, worker record, child session.
 * Display names never identify a worker.
 */
export interface WorkerIdentityRefs {
  readonly jobIds?: ReadonlySet<string>;
  readonly recordIds?: ReadonlySet<string>;
  readonly childSessionIds?: ReadonlySet<string>;
}

const WORKER_IDENTITY_PRECEDENCE: readonly {
  refs: (refs: WorkerIdentityRefs) => ReadonlySet<string> | undefined;
  field: (worker: WorkerTask) => string | undefined;
}[] = [
  { refs: (r) => r.jobIds, field: (w) => w.id },
  { refs: (r) => r.recordIds, field: (w) => w.worker_record_id },
  { refs: (r) => r.childSessionIds, field: (w) => w.child_session_id },
];

/** References naming one job. */
export function workerJobRef(jobId: string | null | undefined): WorkerIdentityRefs {
  const id = jobId?.trim();
  return id ? { jobIds: new Set([id]) } : {};
}

/** Precedence of the first field of `worker` that `refs` names, or undefined. */
function workerIdentityRank(worker: WorkerTask, refs: WorkerIdentityRefs): number | undefined {
  for (let rank = 0; rank < WORKER_IDENTITY_PRECEDENCE.length; rank++) {
    const level = WORKER_IDENTITY_PRECEDENCE[rank]!;
    const value = level.field(worker)?.trim();
    if (value && level.refs(refs)?.has(value)) return rank;
  }
  return undefined;
}

export function matchesWorkerIdentity(worker: WorkerTask, refs: WorkerIdentityRefs): boolean {
  return workerIdentityRank(worker, refs) !== undefined;
}

/** The worker matched by the highest-precedence field; list order breaks ties. */
export function findWorkerByIdentity(
  workers: readonly WorkerTask[],
  refs: WorkerIdentityRefs,
): WorkerTask | undefined {
  let best: WorkerTask | undefined;
  let bestRank = Number.POSITIVE_INFINITY;
  for (const worker of workers) {
    const rank = workerIdentityRank(worker, refs);
    if (rank !== undefined && rank < bestRank) {
      best = worker;
      bestRank = rank;
    }
  }
  return best;
}

/** The identity a worker's History is requested by: its durable record, else its job. */
export function workerHistorySubject(worker: WorkerTask): string {
  return worker.worker_record_id?.trim() || worker.id.trim();
}

/**
 * Resolve the canonical session row for `refs`. A reference to an earlier
 * round's job resolves through `allJobRows` to that worker's canonical row.
 */
export function findSessionWorker(
  workers: readonly WorkerTask[],
  refs: WorkerIdentityRefs,
  allJobRows?: readonly WorkerTask[],
): WorkerTask | undefined {
  const direct = findWorkerByIdentity(workers, refs);
  if (direct || !allJobRows) return direct;
  const historical = findWorkerByIdentity(allJobRows, refs);
  if (!historical) return undefined;
  return workers.find((w) => sameWorkerIdentity(w, historical));
}
