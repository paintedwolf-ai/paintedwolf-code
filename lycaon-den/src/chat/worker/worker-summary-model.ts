import type { WorkerSummaryMeta, WorkerTask } from "../../api/types.ts";
import {
  summaryRowStatus,
  type WorkerRowStatus,
  workerRowStatus,
} from "./workers-model.ts";

/** A summary without a declared status is still settling. */
export function workerSummaryTaskStatus(
  meta?: WorkerSummaryMeta,
  worker?: WorkerTask,
): WorkerRowStatus {
  if (worker) return workerRowStatus(worker);
  return summaryRowStatus(meta?.status) ?? "running";
}
