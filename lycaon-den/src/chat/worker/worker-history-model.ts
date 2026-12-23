import type {
  WorkerHistoryMessage,
  WorkerHistoryResponse,
  WorkerHistoryRound,
  WorkerMessageReadState,
  WorkerMessageSenderRole,
  WorkerReplyState,
  WorkerRoundNextRefused,
  WorkerRoundStartedBy,
} from "../../api/types.ts";
import {
  workerDispositionPresentation,
  type WorkerDispositionBadge,
} from "./worker-state-presentation.ts";
import {
  WORKER_MESSAGE_READ_STATE,
  WORKER_MESSAGE_SENDER_ROLE,
  WORKER_REPLY_STATE,
  WORKER_ROUND_STARTED_BY,
  WORKER_STATE,
  WORKER_STATUS,
} from "../../api/vocab.generated.ts";
import { formatSentenceCase } from "../../format/format-sentence-case.ts";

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
    case WORKER_MESSAGE_SENDER_ROLE.COORDINATOR:
      return "Coordinator";
    case WORKER_MESSAGE_SENDER_ROLE.WORKER:
      return "Worker";
    case WORKER_MESSAGE_SENDER_ROLE.PERSON:
      return "You";
    case WORKER_MESSAGE_SENDER_ROLE.HOST:
      return "Host";
  }
}

export function workerMessageReadStateLabel(state: WorkerMessageReadState): string {
  switch (state) {
    case WORKER_MESSAGE_READ_STATE.READ:
      return "Read";
    case WORKER_MESSAGE_READ_STATE.UNREAD:
      return "Unread";
    case WORKER_MESSAGE_READ_STATE.BLOCKED:
      return "Could not be shown";
  }
}

export function workerReplyStateLabel(state: WorkerReplyState): string {
  switch (state) {
    case WORKER_REPLY_STATE.WAITING:
      return "Waiting for a reply";
    case WORKER_REPLY_STATE.ANSWERED:
      return "Answered";
    case WORKER_REPLY_STATE.ENDED:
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

/** Says how far a working worker may go without its coordinator; one that stopped waits to be instructed. */
export function workerResultsAheadLabel(
  history: Pick<WorkerHistoryResponse, "state" | "results_ahead"> | undefined,
): string | undefined {
  const ahead = history?.results_ahead;
  if (ahead === undefined || history?.state !== WORKER_STATE.WORKING) return undefined;
  if (ahead === 0) return "Waits for the coordinator after each result";
  return ahead === 1
    ? "Can continue on its own while up to 1 result waits for the coordinator"
    : `Can continue on its own while up to ${ahead} results wait for the coordinator`;
}

/** How a round ended: what its report covers once it finished, else the state of its job. */
export function workerRoundStatusLabel(round: Pick<WorkerHistoryRound, "status" | "result">): string | undefined {
  const reported = round.status === WORKER_STATUS.COMPLETE ? round.result?.completion_report?.leg_status : undefined;
  const status = reported ?? round.status;
  return status && formatSentenceCase(status);
}

/** Names a round the worker started by itself; the coordinator's own rounds carry no label. */
export function workerRoundStartedByLabel(startedBy: WorkerRoundStartedBy | undefined): string | undefined {
  return startedBy === WORKER_ROUND_STARTED_BY.CONTINUATION ? "Continuation" : undefined;
}

const NEXT_REFUSED_LABELS: Readonly<Record<WorkerRoundNextRefused, string>> = {
  spend_limit: "Stopped: spend limit reached",
  workflow_stopped: "Stopped: workflow stopped",
  approval_withdrawn: "Stopped: approval withdrawn",
  results_waiting: "Stopped: results waiting",
  result_unsealed: "Stopped: changes could not be saved as a result",
  write_overlap: "Stopped: another worker is writing the same files",
};

/** What followed a settled round, as recorded when it settled. A refusal this build does not know is still a stop. */
export function workerRoundNextLabel(
  round: Pick<WorkerHistoryRound, "next_round" | "next_refused">,
): string | undefined {
  if (round.next_round) return `Continued in round ${round.next_round}`;
  if (round.next_refused) return NEXT_REFUSED_LABELS[round.next_refused] ?? "Stopped";
  return undefined;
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
