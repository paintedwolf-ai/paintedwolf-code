import type {
  CitationGrounding,
  WorkerHistoryMessage,
  WorkerHistoryRound,
  WorkerTask,
} from "../../api/types.ts";

/**
 * A worker's rounds joined to the rows of its child session by job ID
 * (`Message.worker_id` = `WorkerHistoryRound.worker_id` = `WorkerTask.id`).
 * Row order, round order and message order never decide a join.
 */
export type WorkerRoundJoin = {
  /** The coordinator's charter the first round started from. */
  taskText: () => string | undefined;
  /** What the coordinator wrote for the round the job ran: its instruction, or the charter for the first round. */
  assignmentText: (jobId: string | undefined) => string | undefined;
  /** The round's audited evidence, for an answer row that carries none of its own. */
  roundGrounding: (jobId: string | undefined) => CitationGrounding | undefined;
};

export function workerRoundJoin(input: {
  rounds: readonly WorkerHistoryRound[];
  messages: readonly WorkerHistoryMessage[];
  jobs: readonly WorkerTask[];
  /** The worker record's charter from its history, without the host's preamble. */
  brief: string | undefined;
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

  const charter = input.brief?.trim() || undefined;

  return {
    taskText: () => charter,
    assignmentText(jobId) {
      const id = jobId?.trim();
      if (!id) return undefined;
      const round = roundByJob.get(id);
      if (round?.instruction_first_seq != null) return instruction(round);
      // Only a first round starts from the charter; a later one waits for its own instruction.
      const job = jobById.get(id);
      const ordinal = round?.ordinal ?? (job ? (job.round ?? 1) : undefined);
      return ordinal === 1 ? charter : undefined;
    },
    roundGrounding(jobId) {
      const id = jobId?.trim();
      return id ? roundByJob.get(id)?.worker_summary?.grounding : undefined;
    },
  };
}
