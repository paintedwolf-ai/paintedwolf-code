import type {
  WorkerHistoryMessage,
  WorkerHistoryRound,
  WorkerMessageReadState,
  WorkerMessageSenderRole,
  WorkerReplyState,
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

export function workerMessageReadStateLabel(state: WorkerMessageReadState): string {
  switch (state) {
    case "read":
      return "Read";
    case "unread":
      return "Unread";
    case "blocked":
      return "Could not be shown";
  }
}

export function workerReplyStateLabel(state: WorkerReplyState): string {
  switch (state) {
    case "waiting":
      return "Waiting for a reply";
    case "answered":
      return "Answered";
    case "ended":
      return "Closed without a reply";
  }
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
