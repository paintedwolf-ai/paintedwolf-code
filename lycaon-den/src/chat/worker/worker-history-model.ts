import type {
  WorkerHistoryMessage,
  WorkerHistoryRound,
  WorkerInstructionStatus,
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

export type WorkerMessageBadgeTone = "neutral" | "muted" | "warning";

export type WorkerMessageBadge = {
  label: string;
  tone: WorkerMessageBadgeTone;
};

export function workerInstructionStatusLabel(status: WorkerInstructionStatus): string {
  switch (status) {
    case "queued":
      return "Queued";
  }
}

export function workerMessageReadStatePresentation(
  state: WorkerMessageReadState,
): WorkerMessageBadge {
  switch (state) {
    case "read":
      return { label: "Read", tone: "muted" };
    case "unread":
      return { label: "Unread", tone: "neutral" };
    case "blocked":
      return { label: "Could not be shown", tone: "warning" };
  }
}

export function workerReplyStatePresentation(
  state: WorkerReplyState,
): WorkerMessageBadge {
  switch (state) {
    case "waiting":
      return { label: "Waiting for a reply", tone: "warning" };
    case "answered":
      return { label: "Answered", tone: "muted" };
    case "ended":
      return { label: "Ended", tone: "muted" };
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
