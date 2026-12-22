import type {
  CitationGrounding,
  WorkerHistoryMessage,
  WorkerHistoryRound,
  WorkerRoundStartedBy,
} from "../../api/types.ts";
import { workerRoundNextLabel } from "./worker-history-model.ts";

/**
 * A worker's rounds joined to the rows of its child session by job ID
 * (`Message.worker_id` = `WorkerHistoryRound.worker_id`).
 * Row order, round order and message order never decide a join.
 */
export type WorkerRoundJoin = {
  /** What the coordinator gave the round the job ran: its instruction, else the brief it was admitted with. */
  assignmentText: (jobId: string | undefined) => string | undefined;
  /** How the round was started (`dispatch`, `instruction`, or `continuation`). */
  roundStartedBy: (jobId: string | undefined) => WorkerRoundStartedBy | undefined;
  /** Row attribution label derived from `started_by`. */
  assignmentAttribution: (jobId: string | undefined) => "Coordinator" | "Continuation";
  /** Settled continuation or refusal label derived from `next_round` / `next_refused`. */
  roundNextLabel: (jobId: string | undefined) => string | undefined;
  /** The round's audited evidence, for an answer row that carries none of its own. */
  roundGrounding: (jobId: string | undefined) => CitationGrounding | undefined;
};

export function workerRoundJoin(input: {
  rounds: readonly WorkerHistoryRound[];
  messages: readonly WorkerHistoryMessage[];
}): WorkerRoundJoin {
  const roundByJob = new Map<string, WorkerHistoryRound>();
  for (const round of input.rounds) {
    const id = round.worker_id.trim();
    if (id) roundByJob.set(id, round);
  }
  const bodyBySeq = new Map<number, string>();
  for (const message of input.messages) bodyBySeq.set(message.seq, message.body);

  const instruction = (round: WorkerHistoryRound): string | undefined => {
    const first = round.instruction_first_seq;
    const last = round.instruction_last_seq ?? first;
    if (first == null || last == null) return undefined;
    const parts: string[] = [];
    for (let seq = first; seq <= last; seq++) {
      const body = bodyBySeq.get(seq);
      // A range whose messages have not loaded yet resolves once they arrive.
      if (body === undefined) return undefined;
      if (body.trim()) parts.push(body.trim());
    }
    return parts.join("\n\n");
  };

  return {
    assignmentText(jobId) {
      const id = jobId?.trim();
      const round = id ? roundByJob.get(id) : undefined;
      if (!round) return undefined;
      if (round.instruction_first_seq != null) return instruction(round);
      return round.brief?.trim() || undefined;
    },
    roundStartedBy(jobId) {
      const id = jobId?.trim();
      return id ? roundByJob.get(id)?.started_by : undefined;
    },
    assignmentAttribution(jobId) {
      const id = jobId?.trim();
      const round = id ? roundByJob.get(id) : undefined;
      return round?.started_by === "continuation" ? "Continuation" : "Coordinator";
    },
    roundNextLabel(jobId) {
      const id = jobId?.trim();
      const round = id ? roundByJob.get(id) : undefined;
      return round ? workerRoundNextLabel(round) : undefined;
    },
    roundGrounding(jobId) {
      const id = jobId?.trim();
      return id ? roundByJob.get(id)?.worker_summary?.grounding : undefined;
    },
  };
}
