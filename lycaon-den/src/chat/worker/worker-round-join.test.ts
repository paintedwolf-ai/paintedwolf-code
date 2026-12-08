import { describe, expect, it } from "vitest";
import type { CitationGrounding, WorkerHistoryMessage, WorkerHistoryRound, WorkerTask } from "../../api/types.ts";
import { workerRoundJoin } from "./worker-round-join.ts";

const AT = "2026-12-07T10:00:00Z";
const grounding = (handle: string): CitationGrounding => ({
  traced: true,
  cited_evidence: [{ handle, tool_call_id: `${handle}-call`, verdict: "traced" }],
});

const job = (id: string, round: number): WorkerTask => ({
  id, round, worker_record_id: "rec-1", agent_type: "implement", status: "complete", brief: "Standing brief", created_at: AT,
});
const jobs = [job("job-1", 1), job("job-2", 2), job("job-3", 3)];
const worker = { ...jobs[2]!, brief: "Worker brief" };
const rounds: WorkerHistoryRound[] = [
  { ordinal: 1, worker_id: "job-1", created_at: AT, worker_summary: { worker_id: "job-1", agent_type: "implement", status: "complete", envelope: "", grounding: grounding("r1") } },
  { ordinal: 2, worker_id: "job-2", instruction_first_seq: 2, instruction_last_seq: 3, created_at: AT,
    worker_summary: { worker_id: "job-2", agent_type: "implement", status: "complete", envelope: "", grounding: grounding("r2") } },
  { ordinal: 3, worker_id: "job-3", instruction_first_seq: 5, instruction_last_seq: 5, created_at: AT },
];
const messages: WorkerHistoryMessage[] = [
  { seq: 1, sender_role: "worker", body: "A note", delivered: true, created_at: AT },
  { seq: 2, sender_role: "coordinator", round_ordinal: 2, body: "Second round", delivered: true, created_at: AT },
  { seq: 3, sender_role: "coordinator", round_ordinal: 2, body: "and its follow-up", delivered: true, created_at: AT },
  { seq: 4, sender_role: "worker", body: "Another note", delivered: true, created_at: AT },
];

function permutations<T>(rows: readonly T[]): T[][] {
  if (rows.length <= 1) return [[...rows]];
  return rows.flatMap((row, index) =>
    permutations([...rows.slice(0, index), ...rows.slice(index + 1)]).map((rest) => [row, ...rest]));
}

function joined(input: Parameters<typeof workerRoundJoin>[0]) {
  const join = workerRoundJoin(input);
  return jobs.map((row) => ({ text: join.assignmentText(row.id), grounding: join.roundGrounding(row.id) }));
}

describe("workerRoundJoin", () => {
  it("joins each job to its own round whatever order rounds, messages and jobs arrive in", () => {
    const expected = joined({ rounds, messages, jobs, worker });
    expect(expected).toEqual([
      { text: "Standing brief", grounding: rounds[0]!.worker_summary!.grounding },
      { text: "Second round\n\nand its follow-up", grounding: rounds[1]!.worker_summary!.grounding },
      // Round 3's instruction has not loaded, so nothing stands in for it.
      { text: undefined, grounding: undefined },
    ]);
    for (const roundOrder of permutations(rounds)) {
      for (const messageOrder of [messages, [...messages].reverse()]) {
        expect(joined({ rounds: roundOrder, messages: messageOrder, jobs: [...jobs].reverse(), worker })).toEqual(expected);
      }
    }
  });

  it("knows a first round starts from the brief before its round loads, and a later one does not", () => {
    const join = workerRoundJoin({ rounds: [], messages: [], jobs, worker });
    expect(join.assignmentText("job-1")).toBe("Standing brief");
    expect(join.assignmentText("job-2")).toBeUndefined();
    expect(join.assignmentText(undefined)).toBeUndefined();
    expect(join.roundGrounding("job-1")).toBeUndefined();
  });

  it("takes a known round's brief from its worker when the round's job row is not loaded", () => {
    const join = workerRoundJoin({ rounds, messages, jobs: [], worker });
    expect(join.assignmentText("job-1")).toBe("Worker brief");
    // Rounds with an instruction never fall back to the brief.
    expect(join.assignmentText("job-2")).toBe("Second round\n\nand its follow-up");
    expect(join.assignmentText("job-unknown")).toBeUndefined();
  });

  it("never joins by worker record or name", () => {
    const join = workerRoundJoin({ rounds, messages, jobs, worker });
    expect(join.assignmentText("rec-1")).toBeUndefined();
    expect(join.roundGrounding("rec-1")).toBeUndefined();
  });
});
