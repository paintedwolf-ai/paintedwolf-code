import type { BoardView, WorkerTask } from "../../api/types.ts";
import type { PendingCheckpoint } from "../checkpoint/checkpoint-model.ts";
import { boardWorkerForTask } from "../../store/workers-board-sync.ts";
import { pendingWorkerApprovals } from "./worker-approval-model.ts";
import { collapseWorkersByIdentity } from "./worker-identity.ts";
import { WORKER_STATE, WORKER_STATUS } from "../../api/vocab.generated.ts";

export type WorkersTabBadge = {
  kind: "need_you" | "running";
  count: number;
  label: string;
  active: boolean;
};

function isTerminalWorkerStatus(status: WorkerTask["status"]): boolean {
  return status === WORKER_STATUS.COMPLETE || status === WORKER_STATUS.FAILED || status === WORKER_STATUS.CANCELED;
}

/**
 * Distinct family workers that count as running for the Workers tab badge:
 * board states `working` and `asking` only. Held/paused jobs, waiting jobs, and
 * completed jobs with open overlays never count as running.
 */
function runningWorkerCount(
  workers: readonly WorkerTask[],
  board?: BoardView,
): number {
  let count = 0;
  for (const worker of collapseWorkersByIdentity(workers)) {
    if (isTerminalWorkerStatus(worker.status)) {
      continue;
    }
    const bw = boardWorkerForTask(board, worker);
    const boardMatchesJob =
      bw != null &&
      (!bw.latest_job_id?.trim() || bw.latest_job_id.trim() === worker.id.trim());
    if (boardMatchesJob) {
      if (bw.state === WORKER_STATE.WORKING || bw.state === WORKER_STATE.ASKING) {
        count += 1;
      }
      continue;
    }
    if (worker.status === WORKER_STATUS.RUNNING) {
      count += 1;
    }
  }
  return count;
}

/**
 * Workers tab badge:
 * - "N need you" (active) for distinct family workers with a pending human checkpoint approval.
 * - "N running" (neutral) otherwise, counting board states `working` and `asking`.
 * - undefined when neither applies.
 */
export function workersTabBadge(
  workers: readonly WorkerTask[],
  checkpoints: readonly PendingCheckpoint[],
  board?: BoardView,
): WorkersTabBadge | undefined {
  const approvalWorkers = new Set(
    pendingWorkerApprovals(workers, checkpoints).map((a) => a.jobId),
  );
  if (approvalWorkers.size > 0) {
    return {
      kind: "need_you",
      count: approvalWorkers.size,
      label: `${approvalWorkers.size} need you`,
      active: true,
    };
  }
  const running = runningWorkerCount(workers, board);
  if (running > 0) {
    return {
      kind: "running",
      count: running,
      label: `${running} running`,
      active: false,
    };
  }
  return undefined;
}
