import { describe, expect, it } from "vitest";
import type { CitationGrounding, WorkerHistoryMessage, WorkerHistoryRound } from "../../api/types.ts";
import { workerRoundJoin } from "./worker-round-join.ts";

const AT = "2026-12-07T10:00:00Z";
const grounding = (handle: string): CitationGrounding => ({
  traced: true,
  cited_evidence: [{ handle, tool_call_id: `${handle}-call`, verdict: "traced" }],
});

const charter = "Goal:\nShip the charter\n\nDone when:\n- Tests pass";
const rounds: WorkerHistoryRound[] = [
  { ordinal: 1, worker_id: "job-1", brief: charter, created_at: AT,
    worker_summary: { worker_id: "job-1", agent_type: "implement", status: "complete", envelope: "", grounding: grounding("r1") } },
  { ordinal: 2, worker_id: "job-2", brief: "Replaced charter", instruction_first_seq: 2, instruction_last_seq: 3, created_at: AT,
    worker_summary: { worker_id: "job-2", agent_type: "implement", status: "complete", envelope: "", grounding: grounding("r2") } },
  { ordinal: 3, worker_id: "job-3", brief: "Replaced charter", instruction_first_seq: 5, instruction_last_seq: 5, created_at: AT },
];
const messages: WorkerHistoryMessage[] = [
  { seq: 1, sender_role: "worker", body: "A note", delivered: true, created_at: AT },
  { seq: 2, sender_role: "coordinator", round_ordinal: 2, body: "Second round", delivered: true, created_at: AT },
  { seq: 3, sender_role: "coordinator", round_ordinal: 2, body: "and its follow-up", delivered: true, created_at: AT },
  { seq: 4, sender_role: "worker", body: "Another note", delivered: true, created_at: AT },
];
const jobIds = ["job-1", "job-2", "job-3"];

function permutations<T>(rows: readonly T[]): T[][] {
  if (rows.length <= 1) return [[...rows]];
  return rows.flatMap((row, index) =>
    permutations([...rows.slice(0, index), ...rows.slice(index + 1)]).map((rest) => [row, ...rest]));
}

function joined(input: Parameters<typeof workerRoundJoin>[0]) {
  const join = workerRoundJoin(input);
  return jobIds.map((id) => ({ text: join.assignmentText(id), grounding: join.roundGrounding(id) }));
}

describe("workerRoundJoin", () => {
  it("joins each job to its own round whatever order rounds and messages arrive in", () => {
    const expected = joined({ rounds, messages });
    expect(expected).toEqual([
      { text: charter, grounding: rounds[0]!.worker_summary!.grounding },
      { text: "Second round\n\nand its follow-up", grounding: rounds[1]!.worker_summary!.grounding },
      // Round 3's instruction has not loaded, so nothing stands in for it.
      { text: undefined, grounding: undefined },
    ]);
    for (const roundOrder of permutations(rounds)) {
      for (const messageOrder of [messages, [...messages].reverse()]) {
        expect(joined({ rounds: roundOrder, messages: messageOrder })).toEqual(expected);
      }
    }
  });

  it("gives a round without an instruction the brief it was admitted with, and a round with neither nothing", () => {
    const join = workerRoundJoin({
      rounds: [
        { ordinal: 2, worker_id: "job-briefed", brief: "Charter for round two", created_at: AT },
        { ordinal: 2, worker_id: "job-bare", created_at: AT },
      ],
      messages,
    });
    expect(join.assignmentText("job-briefed")).toBe("Charter for round two");
    expect(join.assignmentText("job-bare")).toBeUndefined();
    expect(join.assignmentText("job-unloaded")).toBeUndefined();
    expect(join.assignmentText(undefined)).toBeUndefined();
  });

  it("derives continuation attribution and next-round labels from started_by, next_round, and next_refused", () => {
    const join = workerRoundJoin({
      rounds: [
        { ordinal: 1, worker_id: "job-1", started_by: "dispatch", next_round: 2, brief: charter, created_at: AT },
        { ordinal: 2, worker_id: "job-2", started_by: "continuation", next_refused: "results_waiting", brief: charter, created_at: AT },
        { ordinal: 3, worker_id: "job-3", started_by: "instruction", brief: charter, created_at: AT },
      ],
      messages,
    });
    expect(join.roundStartedBy("job-1")).toBe("dispatch");
    expect(join.roundStartedBy("job-2")).toBe("continuation");
    expect(join.roundStartedBy("job-3")).toBe("instruction");
    expect(join.roundStartedBy("missing")).toBeUndefined();

    expect(join.assignmentAttribution("job-1")).toBe("Coordinator");
    expect(join.assignmentAttribution("job-2")).toBe("Continuation");
    expect(join.assignmentAttribution("job-3")).toBe("Coordinator");
    expect(join.assignmentAttribution("missing")).toBe("Coordinator");

    expect(join.roundNextLabel("job-1")).toBe("Continued in round 2");
    expect(join.roundNextLabel("job-2")).toBe("Stopped: results waiting");
    expect(join.roundNextLabel("job-3")).toBeUndefined();
    expect(join.roundNextLabel("missing")).toBeUndefined();
  });
});
