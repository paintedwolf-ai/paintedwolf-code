import type { CitationGrounding, WorkerHistoryMessage, WorkerHistoryRound } from "../../api/types.ts";

/**
 * A worker's rounds joined to the rows of its child session by job ID
 * (`Message.worker_id` = `WorkerHistoryRound.worker_id`).
 * Row order, round order and message order never decide a join.
 */
export type WorkerRoundJoin = {
  /** What the coordinator gave the round the job ran: its instruction, else the brief it was admitted with. */
  assignmentText: (jobId: string | undefined) => string | undefined;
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
  const messageBySeq = new Map<number, WorkerHistoryMessage>();
  for (const message of input.messages) messageBySeq.set(message.seq, message);

  const instruction = (round: WorkerHistoryRound): string | undefined => {
    const first = round.instruction_first_seq;
    const last = round.instruction_last_seq ?? first;
    if (first == null || last == null) return undefined;
    const parts: string[] = [];
    for (let seq = first; seq <= last; seq++) {
      const message = messageBySeq.get(seq);
      // A range whose messages have not loaded yet resolves once they arrive.
      if (!message) return undefined;
      // Notes sent between two instructions are no part of the assignment.
      if (message.kind === "instruction" && message.body.trim()) parts.push(message.body.trim());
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
    roundGrounding(jobId) {
      const id = jobId?.trim();
      return id ? roundByJob.get(id)?.worker_summary?.grounding : undefined;
    },
  };
}
