import type { WorkerMergeStatus, WorkerResultDisposition, WorkerTask } from "../../api/types.ts";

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
  return worker.scope?.mode === "write";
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
  return isWriteScoped(worker) && worker.status === "complete";
}

/** Parent chat only receives diffs after the overlay has permanently landed. */
export function workerShowsAcceptedBranchEdits(worker: WorkerTask): boolean {
  return (
    worker.merge_status === "merged" ||
    worker.result_disposition === "landed"
  );
}

