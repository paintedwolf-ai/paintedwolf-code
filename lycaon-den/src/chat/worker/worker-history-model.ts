import type {
  WorkerHistoryMessage,
  WorkerHistoryRound,
  WorkerInstructionStatus,
  WorkerMessageSenderRole,
  WorkerResultOperation,
  WorkerRoundNextRefused,
  WorkerRoundStartedBy,
} from "../../api/types.ts";
import {
  workerDispositionPresentation,
  type WorkerDispositionBadge,
} from "./worker-state-presentation.ts";

export const WORKER_HISTORY_PAGE_LIMIT = 20;

export type WorkerHistoryFocusTarget = {
  messageSeq?: number;
  roundJobId?: string;
};

export function workerHistorySectionId(workerId: string): string {
  return `worker-history-${workerId}`;
}

export function workerHistorySenderLabel(role: WorkerMessageSenderRole): string {
  switch (role) {
    case "coordinator":
      return "Coordinator";
    case "worker":
      return "Worker";
    case "person":
      return "You";
    case "host":
      return "Host";
  }
}

export function workerInstructionStatusLabel(status: WorkerInstructionStatus): string | undefined {
  switch (status) {
    case "applied":
      return "Applied";
    case "queued":
      return "Queued";
    default:
      return undefined;
  }
}

export function workerRoundStartedByLabel(
  startedBy: WorkerRoundStartedBy | undefined,
): string | undefined {
  return startedBy === "continuation" ? "Continuation" : undefined;
}

const NEXT_REFUSED_LABELS: Readonly<Record<WorkerRoundNextRefused, string>> = {
  spend_limit: "Stopped: spend limit reached",
  workflow_stopped: "Stopped: workflow stopped",
  approval_withdrawn: "Stopped: approval withdrawn",
  results_waiting: "Stopped: results waiting",
  result_unsealed: "Stopped: result unsealed",
  write_overlap: "Stopped: write overlap",
  coordination_denied: "Stopped: coordination denied",
};

export function workerRoundNextRefusedLabel(reason: WorkerRoundNextRefused): string {
  return NEXT_REFUSED_LABELS[reason];
}

export function workerRoundNextLabel(
  round: Pick<WorkerHistoryRound, "next_round" | "next_refused">,
): string | undefined {
  if (round.next_round != null && round.next_round >= 2) {
    return `Continued in round ${round.next_round}`;
  }
  if (round.next_refused) {
    return workerRoundNextRefusedLabel(round.next_refused);
  }
  return undefined;
}

export function workerRoundAdmitsOperation(
  round: Pick<WorkerHistoryRound, "operations">,
  op: WorkerResultOperation,
): boolean {
  return Boolean(round.operations?.includes(op));
}

export function mergeWorkerHistoryMessages(
  existing: readonly WorkerHistoryMessage[],
  incoming: readonly WorkerHistoryMessage[],
): WorkerHistoryMessage[] {
  const bySeq = new Map<number, WorkerHistoryMessage>();
  for (const row of existing) bySeq.set(row.seq, row);
  for (const row of incoming) bySeq.set(row.seq, row);
  return [...bySeq.values()].sort((a, b) => a.seq - b.seq);
}

export function mergeWorkerHistoryRounds(
  existing: readonly WorkerHistoryRound[],
  incoming: readonly WorkerHistoryRound[],
): WorkerHistoryRound[] {
  const byOrdinal = new Map<number, WorkerHistoryRound>();
  for (const row of existing) byOrdinal.set(row.ordinal, row);
  for (const row of incoming) byOrdinal.set(row.ordinal, row);
  return [...byOrdinal.values()].sort((a, b) => a.ordinal - b.ordinal);
}

export function workerRoundDisposition(round: WorkerHistoryRound): WorkerDispositionBadge | undefined {
  return workerDispositionPresentation(round);
}

export function resolveHistoryFocusElement(
  root: HTMLElement | undefined,
  target: WorkerHistoryFocusTarget,
): { element: HTMLElement | null; key: string | null } {
  if (target.messageSeq != null) {
    const el = root?.querySelector<HTMLElement>(`[data-message-seq="${target.messageSeq}"]`) ?? null;
    if (el) return { element: el, key: `msg:${target.messageSeq}` };
  }
  const jobId = target.roundJobId?.trim();
  if (jobId) {
    const el =
      root?.querySelector<HTMLElement>(`[data-round-job-id="${CSS.escape(jobId)}"]`) ?? null;
    if (el) return { element: el, key: `round:${jobId}` };
  }
  const replyEl = root?.querySelector<HTMLElement>('[data-needs-reply="true"]') ?? null;
  const seq = replyEl?.getAttribute("data-message-seq");
  return { element: replyEl, key: seq ? `msg:${seq}` : null };
}
