import type {
  CitationGrounding,
  WorkerHistoryRound,
  WorkerSummaryMeta,
  WorkerTask,
} from "../../api/types.ts";
import { citationGroundingPresent } from "../grounding/citation-grounding-model.ts";
import { matchesWorkerIdentity, workerJobRef } from "./worker-identity.ts";
import { matchesWorkerIdentity, workerJobRef } from "./worker-identity.ts";
import {
  workerFailureDisplay,
  workerFailureStatusLines,
} from "./worker-failure-model.ts";

export type WorkerEvidenceOutcome = "traced" | "partial" | "evidence_optional" | "pending" | "failed";

/** Fallback evidence copy when the host has not attached a grounding audit. */
export type WorkerEvidenceFallbackView = {
  jobId: string;
  outcome: WorkerEvidenceOutcome;
  headline: string;
  hintCode?: string;
  statusLines: string[];
};

export function workerEvidenceSectionId(jobId: string): string {
  return `worker-evidence-${jobId.trim()}`;
}

export function workerEvidenceJobId(
  meta?: WorkerSummaryMeta,
  worker?: WorkerTask,
  jobIdFallback?: string,
): string | undefined {
  return (
    jobIdFallback?.trim() ||
    meta?.worker_id?.trim() ||
    worker?.id?.trim() ||
    undefined
  );
}

/** Sealed result handle reviewed by a reviewer worker round. */
export function workerReviewedResultHandle(
  meta?: WorkerSummaryMeta,
  worker?: WorkerTask,
): string | undefined {
  return worker?.review_of?.trim() || meta?.review_of?.trim() || undefined;
}

function workerStillRunning(worker?: WorkerTask): boolean {
  if (!worker) return false;
  return (
    worker.status === "running" ||
    worker.status === "pending" ||
    worker.status === "waiting" ||
    worker.status === "held"
  );
}

/**
 * The audit for one job: the round summary's when it names that job, else the
 * worker row's when the row is that job. The job is the one selected, else the
 * summary's own, else the row's.
 */
export function resolveCitationGrounding(
  meta?: WorkerSummaryMeta,
  worker?: WorkerTask,
  selectedJobId?: string,
): CitationGrounding | undefined {
  const jobId = workerEvidenceJobId(meta, worker, selectedJobId);
  if (!jobId) return undefined;
  if (meta?.grounding && meta.worker_id.trim() === jobId) return meta.grounding;
  return worker && matchesWorkerIdentity(worker, workerJobRef(jobId)) ? worker.result?.grounding : undefined;
}

function pendingView(
  jobId: string,
  headline: string,
  statusLines: string[],
): WorkerEvidenceFallbackView {
  return {
    jobId,
    outcome: "pending",
    headline,
    statusLines,
  };
}

/** Pending/failed/unavailable copy when no structured grounding audit is on the wire. */
export function buildWorkerEvidenceFallbackView(
  meta: WorkerSummaryMeta | undefined,
  worker: WorkerTask | undefined,
  jobIdFallback?: string,
): WorkerEvidenceFallbackView | undefined {
  const jobId = workerEvidenceJobId(meta, worker, jobIdFallback);
  if (!jobId) return undefined;

  const grounding = resolveCitationGrounding(meta, worker, jobId);
  if (citationGroundingPresent(grounding)) return undefined;

  if (worker?.status === "failed" || worker?.status === "canceled") {
    const failure = workerFailureDisplay(worker);
    return {
      jobId,
      outcome: "failed",
      headline: failure?.headline ?? "Worker failed",
      hintCode: failure?.code,
      statusLines: workerFailureStatusLines(failure),
    };
  }

  if (workerStillRunning(worker)) {
    return pendingView(jobId, "Verification pending", [
      "Runs when the worker finishes and the host checks summary citations against tool history.",
    ]);
  }

  return pendingView(jobId, "Verification audit unavailable", [
    "This worker run has no grounding audit on the wire.",
  ]);
}

/** The result a reviewer round reviewed; the live worker row speaks only for its own job. */
export function workerRoundReviewedHandle(
  round: WorkerHistoryRound,
  worker: WorkerTask,
): string | undefined {
  const liveJob = matchesWorkerIdentity(worker, workerJobRef(round.worker_id)) ? worker : undefined;
  return round.review_of?.trim() || workerReviewedResultHandle(round.worker_summary, liveJob);
}

/** Whether the Evidence section has an entry for a round, or for the live job before any round loads. */
export function workerEvidencePresent(
  worker: WorkerTask,
  round: WorkerHistoryRound | undefined,
): boolean {
  const meta = round?.worker_summary;
  const reviewed = round ? workerRoundReviewedHandle(round, worker) : workerReviewedResultHandle(meta, worker);
  if (reviewed) return true;
  if (citationGroundingPresent(resolveCitationGrounding(meta, worker))) return true;
  return Boolean(buildWorkerEvidenceFallbackView(meta, worker, round?.worker_id.trim() || worker.id));
}
