import type {
  WorkerHistoryMessage,
  WorkerHistoryRound,
  WorkerMessageReadState,
  WorkerMessageSenderRole,
  WorkerReplyState,
  WorkerRoundNextRefused,
  WorkerRoundStartedBy,
} from "../../api/types.ts";
import { formatSentenceCase } from "../../format/format-sentence-case.ts";
import {
  workerDispositionPresentation,
  type WorkerDispositionBadge,
} from "./worker-state-presentation.ts";
import {
  COMPLETION_LEG_STATUS,
  WORKER_MESSAGE_READ_STATE,
  WORKER_MESSAGE_SENDER_ROLE,
  WORKER_REPLY_STATE,
  WORKER_ROUND_NEXT_REFUSED,
  WORKER_ROUND_STARTED_BY,
  WORKER_STATUS,
} from "../../api/vocab.generated.ts";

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

export function workerRoundStatusLabel(round: WorkerHistoryRound): string | undefined {
  if (!round.status) return undefined;
  if (round.status === WORKER_STATUS.COMPLETE) {
    const legStatus = round.result?.completion_report?.leg_status;
    if (legStatus === COMPLETION_LEG_STATUS.PARTIAL) return "Partial";
    if (legStatus === COMPLETION_LEG_STATUS.BLOCKED) return "Blocked";
    return "Complete";
  }
  return formatSentenceCase(round.status);
}

export function workerRoundStartedByLabel(startedBy?: WorkerRoundStartedBy): string | undefined {
  if (startedBy === WORKER_ROUND_STARTED_BY.CONTINUATION) {
    return "Continued on its own";
  }
  return undefined;
}

const NEXT_REFUSED_LABEL = {
  [WORKER_ROUND_NEXT_REFUSED.SPEND_LIMIT]: "No next round · spend limit reached",
  [WORKER_ROUND_NEXT_REFUSED.WORKFLOW_STOPPED]: "No next round · workflow stopped",
  [WORKER_ROUND_NEXT_REFUSED.APPROVAL_WITHDRAWN]: "No next round · blueprint approval withdrawn",
  [WORKER_ROUND_NEXT_REFUSED.RESULTS_WAITING]: "No next round · earlier results waiting",
  [WORKER_ROUND_NEXT_REFUSED.RESULT_UNSEALED]: "No next round · previous changes could not be sealed",
  [WORKER_ROUND_NEXT_REFUSED.WRITE_OVERLAP]: "No next round · write paths overlap another worker",
  [WORKER_ROUND_NEXT_REFUSED.COORDINATION_PROFILE_REQUIRED]: "No next round · coordination profile required",
  [WORKER_ROUND_NEXT_REFUSED.INSTRUCTIONS_UNREADABLE]: "No next round · saved instructions unreadable",
} as const satisfies Record<WorkerRoundNextRefused, string>;

export function workerRoundNextRefusedLabel(reason?: WorkerRoundNextRefused): string | undefined {
  return reason ? NEXT_REFUSED_LABEL[reason] : undefined;
}

const ROUND_CHANGED_FILES_SAMPLE_LIMIT = 5;

export type WorkerRoundChangedFiles = {
  paths: readonly string[];
  omitted: number;
};

export function workerRoundChangedFiles(round: WorkerHistoryRound): WorkerRoundChangedFiles | undefined {
  const report = round.result?.change_report;
  if (!report) return undefined;
  const sample = report.changed?.sample;
  if (sample && sample.length > 0) {
    return { paths: sample, omitted: report.changed?.omitted ?? 0 };
  }
  const paths = report.changed_paths;
  if (paths && paths.length > 0) {
    return {
      paths: paths.slice(0, ROUND_CHANGED_FILES_SAMPLE_LIMIT),
      omitted: Math.max(0, paths.length - ROUND_CHANGED_FILES_SAMPLE_LIMIT),
    };
  }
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
