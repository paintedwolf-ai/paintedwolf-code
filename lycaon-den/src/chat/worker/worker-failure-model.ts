import { isWorkerStatusUnsuccessful } from "../../api/vocab-groups.generated.ts";
import type { WorkerTask } from "../../api/types.ts";
import { WORKER_STATUS } from "../../api/vocab.generated.ts";

export type WorkerFailureDisplay = {
  headline: string;
  message: string;
  suggestedAction?: string;
  code?: string;
};

const GENERIC_FAILED: WorkerFailureDisplay = {
  headline: "Worker failed",
  message: "Worker did not complete.",
};

/** User-facing copy for terminal worker execute failures (wire failure from sidecar). */
export function workerFailureDisplay(worker?: WorkerTask): WorkerFailureDisplay | undefined {
  if (!worker || !isWorkerStatusUnsuccessful(worker.status)) {
    return undefined;
  }
  if (worker.status === WORKER_STATUS.CANCELED) {
    return {
      headline: "Worker canceled",
      message: worker.error?.trim() || "Worker was canceled before completion.",
    };
  }
  const failure = worker.failure;
  if (failure?.message?.trim()) {
    return {
      headline: failure.title?.trim() || GENERIC_FAILED.headline,
      message: failure.message.trim(),
      suggestedAction: failure.suggested_action?.trim() || undefined,
      code: failure.code?.trim() || undefined,
    };
  }
  const err = worker.error?.trim();
  if (err) {
    return {
      headline: GENERIC_FAILED.headline,
      message: err,
    };
  }
  return GENERIC_FAILED;
}

export function workerFailureStatusLines(
  display: WorkerFailureDisplay | undefined,
): string[] {
  if (!display) return [];
  const lines = [display.message];
  if (display.suggestedAction) lines.push(display.suggestedAction);
  return lines;
}
