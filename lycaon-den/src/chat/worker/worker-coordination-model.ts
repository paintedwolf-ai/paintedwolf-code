import type {
  BoardView,
  FindingsDigest,
  Finding,
  WorkerTask,
} from "../../api/types.ts";
import { boardWorkerForTask } from "../../store/workers-board-sync.ts";

/** Notes this worker posted (record_finding agent = job id). */
export function findingsByWorker(
  findings: FindingsDigest | undefined,
  jobId: string,
): Finding[] {
  const id = jobId.trim();
  if (!id || !findings?.findings?.length) return [];
  return findings.findings.filter((row) => row.agent?.trim() === id);
}

/** Peer notes this worker receives — findings from other jobs. */
export function siblingNotesFor(
  findings: FindingsDigest | undefined,
  jobId: string,
  since?: string,
): Finding[] {
  const id = jobId.trim();
  if (!id || !findings?.findings?.length) return [];
  const sinceMs = since ? Date.parse(since) : Number.NaN;
  return findings.findings.filter((row) => {
    const agent = row.agent?.trim();
    if (!agent || agent === id) return false;
    if (Number.isFinite(sinceMs) && row.recorded_at) {
      const tsMs = Date.parse(row.recorded_at);
      if (Number.isFinite(tsMs) && tsMs <= sinceMs) return false;
    }
    return true;
  });
}

/** Paths this worker's live round holds. */
export function reservationsFor(
  board: BoardView | undefined,
  worker: WorkerTask,
): string[] {
  const paths = boardWorkerForTask(board, worker)?.reservations ?? [];
  return paths.filter((path) => path.trim());
}

/** How the worker's held result lands: the files that keep it from landing, the workers whose results go first, and whether the host could not tell. */
export function landingFor(
  board: BoardView | undefined,
  worker: WorkerTask,
): { conflicts: string[]; broken: string[]; after: string[]; unknown: boolean } {
  const row = boardWorkerForTask(board, worker);
  const entries = board?.overlay_merge_plan?.entries ?? [];
  const entry = row?.latest_job_id === worker.id
    ? entries.find((candidate) => candidate.overlay_id === row.result_handle)
    : undefined;
  const first = entry?.promote_after ?? [];
  return {
    conflicts: entry?.conflict_paths ?? [],
    broken: entry?.broken_paths ?? [],
    after: entries
      .filter((candidate) => first.includes(candidate.overlay_id))
      .map((candidate) => candidate.worker),
    unknown: entry?.merge === "unknown",
  };
}

export function findingAgentLabel(
  workers: readonly WorkerTask[] | undefined,
  agent: string | undefined,
): string {
  const id = agent?.trim() ?? "";
  if (!id) return "";
  const row = workers?.find((w) => w.id === id);
  return row?.label ?? "";
}
