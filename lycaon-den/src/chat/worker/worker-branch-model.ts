import type { WorkerMergeStatus, WorkerResultDisposition, WorkerTask } from "../../api/types.ts";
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
  rejected: true,
  shelved: true,
} as const satisfies Record<WorkerResultDisposition, boolean>;

const MERGE_STATUS_OVERLAY_OPEN = {
  pending: true,
  applying: true,
  rebasing: true,
  merged: false,
  rejected: false,
  orphaned: false,
  aborted: false,
} as const satisfies Record<WorkerMergeStatus, boolean>;

function isWriteScoped(worker: WorkerTask): boolean {
  return worker.scope?.mode === TASK_SCOPE_MODE.WRITE;
}

/** Pending, applying, and rebasing overlays remain open; terminal dispositions close them. */
export function workerOverlayOpen(worker: WorkerTask): boolean {
  if (worker.result_disposition && RESULT_DISPOSITION_CLOSES_OVERLAY[worker.result_disposition]) {
    return false;
  }
  if (worker.merge_status) {
    return MERGE_STATUS_OVERLAY_OPEN[worker.merge_status];
  }
  // Write worker finished before merge_status arrives on SSE.
  return isWriteScoped(worker) && worker.status === WORKER_STATUS.COMPLETE;
}

/** Parent chat only receives diffs after the overlay has permanently landed. */
export function workerShowsAcceptedBranchEdits(worker: WorkerTask): boolean {
  return (
    worker.merge_status === WORKER_MERGE_STATUS.MERGED ||
    worker.result_disposition === WORKER_RESULT_DISPOSITION.LANDED
  );
}

