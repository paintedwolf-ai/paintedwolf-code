import type { WorkerTask } from "../../api/types.ts";
import {
  TASK_SCOPE_MODE,
  WORKER_MERGE_STATUS,
  WORKER_RESULT_DISPOSITION,
  WORKER_STATUS,
} from "../../api/vocab.generated.ts";

function isWriteScoped(worker: WorkerTask): boolean {
  return worker.scope?.mode === TASK_SCOPE_MODE.WRITE;
}

/** Pending, applying, and rebasing overlays remain open; terminal dispositions close them. */
export function workerOverlayOpen(worker: WorkerTask): boolean {
  if (
    worker.result_disposition === WORKER_RESULT_DISPOSITION.LANDED ||
    worker.result_disposition === WORKER_RESULT_DISPOSITION.REJECTED ||
    worker.result_disposition === WORKER_RESULT_DISPOSITION.SHELVED
  ) {
    return false;
  }
  switch (worker.merge_status) {
    case WORKER_MERGE_STATUS.PENDING:
    case WORKER_MERGE_STATUS.APPLYING:
    case WORKER_MERGE_STATUS.REBASING:
      return true;
    case WORKER_MERGE_STATUS.MERGED:
    case WORKER_MERGE_STATUS.REJECTED:
    case WORKER_MERGE_STATUS.ORPHANED:
    case WORKER_MERGE_STATUS.ABORTED:
      return false;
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

