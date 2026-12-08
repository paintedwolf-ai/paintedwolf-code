import type {
  CitationGrounding,
  WorkerHistoryMessage,
  WorkerHistoryRound,
  WorkerTask,
} from "../../api/types.ts";
import { workerDispatchBrief } from "./workers-model.ts";

/**
 * A worker's rounds joined to the rows of its child session by job ID
 * (`Message.worker_id` = `WorkerHistoryRound.worker_id` = `WorkerTask.id`).
 * Row order, round order and message order never decide a join.
 */
export type WorkerRoundJoin = {
  /** What the coordinator wrote for the round the job ran: its instruction, or the brief when the round names none. */
  assignmentText: (jobId: string | undefined) => string | undefined;
  /** The round's audited evidence, for an answer row that carries none of its own. */
  roundGrounding: (jobId: string | undefined) => CitationGrounding | undefined;
};

export function workerRoundJoin(input: {
  rounds: readonly WorkerHistoryRound[];
  messages: readonly WorkerHistoryMessage[];
  jobs: readonly WorkerTask[];
  /** The worker every round belongs to; its brief stands in for a round whose job row is not loaded. */
  worker: WorkerTask;
}): WorkerRoundJoin {
  const roundByJob = new Map<string, WorkerHistoryRound>();
  for (const round of input.rounds) {
    const id = round.worker_id.trim();
    if (id) roundByJob.set(id, round);
  }
  const jobById = new Map<string, WorkerTask>();
  for (const job of input.jobs) jobById.set(job.id.trim(), job);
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
      if (!id) return undefined;
      const round = roundByJob.get(id);
      const job = jobById.get(id);
      if (round?.instruction_first_seq != null) return instruction(round);
      // Without its round, only a first round is known to start from the brief.
      if (!round && (job?.round ?? 1) > 1) return undefined;
      const source = job ?? (round ? input.worker : undefined);
      const brief = source ? workerDispatchBrief(source) : "";
      return brief || undefined;
    },
    roundGrounding(jobId) {
      const id = jobId?.trim();
      return id ? roundByJob.get(id)?.worker_summary?.grounding : undefined;
    },
  };
}
