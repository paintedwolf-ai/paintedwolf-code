import type { WorkerTask } from "../../api/types.ts";

function isWriteScoped(worker: WorkerTask): boolean {
  return worker.scope?.mode === "write";
}

/** Pending, applying, and rebasing overlays remain open; terminal dispositions close them. */
export function workerOverlayOpen(worker: WorkerTask): boolean {
  if (
    worker.result_disposition === "landed" ||
    worker.result_disposition === "rejected" ||
    worker.result_disposition === "shelved"
  ) {
    return false;
  }
  switch (worker.merge_status) {
    case "pending":
    case "applying":
    case "rebasing":
      return true;
    case "merged":
    case "rejected":
    case "orphaned":
    case "aborted":
      return false;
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

