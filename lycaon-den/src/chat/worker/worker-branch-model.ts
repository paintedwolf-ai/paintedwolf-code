import type { WorkerResultDisposition, WorkerTask } from "../../api/types.ts";
import { isWorkerMergeStatusInFlight } from "../../api/vocab-groups.generated.ts";
import {
  TASK_SCOPE_MODE,
  WORKER_MERGE_STATUS,
  WORKER_RESULT_DISPOSITION,
  WORKER_STATUS,
} from "../../api/vocab.generated.ts";
const RESULT_DISPOSITION_CLOSES_OVERLAY = {
  unaccounted: false,
  open: false,
  accounted: false,
  landed: true,
  undone: true,
  rejected: true,
  shelved: true,
} as const satisfies Record<WorkerResultDisposition, boolean>;

function isWriteScoped(worker: WorkerTask): boolean {
  return worker.scope?.mode === TASK_SCOPE_MODE.WRITE;
}

/** An in-flight merge keeps the overlay open; terminal dispositions close it. */
export function workerOverlayOpen(worker: WorkerTask): boolean {
  if (worker.result_disposition && RESULT_DISPOSITION_CLOSES_OVERLAY[worker.result_disposition]) {
    return false;
  }
  if (worker.merge_status) {
    return isWorkerMergeStatusInFlight(worker.merge_status);
  }
  // Write worker finished before merge_status arrives on SSE.
  return isWriteScoped(worker) && worker.status === WORKER_STATUS.COMPLETE;
}

/** Parent chat only receives diffs of a landing that still stands. A rewind leaves merge_status merged. */
export function workerShowsAcceptedBranchEdits(worker: WorkerTask): boolean {
  if (worker.result_disposition === WORKER_RESULT_DISPOSITION.UNDONE) return false;
  return (
    worker.merge_status === WORKER_MERGE_STATUS.MERGED ||
    worker.result_disposition === WORKER_RESULT_DISPOSITION.LANDED
  );
}

