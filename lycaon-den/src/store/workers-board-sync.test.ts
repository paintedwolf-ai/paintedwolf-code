import { describe, expect, it } from "vitest";
import type { WorkerTask } from "../api/types.ts";
import { boardWorkerForTask, reconcileWorkersFromBoard } from "./workers-board-sync.ts";

const baseBoard = {
  summary: "All workers complete.",
  repo: { languages: [], file_count: 0, generated_at: "t" },
  cost: null,
  pack_content_hash: "h",
  detail_level: "compact" as const,
  board: "",
  board_chars: 0,
  truncated: false,
  generated_at: "t",
  now_line: "Now: t",
};

describe("reconcileWorkersFromBoard", () => {
  const row = (id: string, extra: Partial<WorkerTask> = {}): WorkerTask => ({
    id,
    label: "implementer",
    agent_type: "implementer",
    status: "complete",
    created_at: "t",
    ...extra,
  });

  it("applies the worker's identity to every round and its latest result to the latest round", () => {
    const workers = [row("job-1", { worker_record_id: "rec-1" }), row("job-2", { worker_record_id: "rec-1" })];
    const next = reconcileWorkersFromBoard(workers, {
      ...baseBoard,
      workers: [
        {
          worker_id: "rec-1",
          name: "parser",
          agent_type: "implementer",
          state: "delivered",
          child_session_id: "child-1",
          latest_job_id: "job-2",
          round: 2,
          result_handle: "parser#2",
          result_disposition: "landed",
        },
      ],
    });
    expect(next[0]).toMatchObject({ worker_name: "parser", child_session_id: "child-1" });
    expect(next[0]?.result_handle).toBeUndefined();
    expect(next[1]).toMatchObject({
      worker_name: "parser",
      round: 2,
      result_handle: "parser#2",
      result_disposition: "landed",
    });
  });

  it("returns the same workers array when board reconcile is a no-op", () => {
    const workers = [row("job-1", { worker_name: "parser", round: 1 })];
    const next = reconcileWorkersFromBoard(workers, {
      ...baseBoard,
      workers: [{ name: "parser", agent_type: "implementer", state: "idle", latest_job_id: "job-1", round: 1 }],
    });
    expect(next).toBe(workers);
  });

  it("returns the same workers array when the board has no workers", () => {
    const workers = [row("job-1", { status: "running" })];
    expect(reconcileWorkersFromBoard(workers, baseBoard)).toBe(workers);
  });

  it("prevents same-name workers from distinct parent sessions from matching another session's board", () => {
    const sess1Worker = row("job-s1", {
      parent_session_id: "sess-1",
      worker_name: "parser",
      worker_record_id: "rec-s1",
      child_session_id: "child-s1",
    });
    const sess2Worker = row("job-s2", {
      parent_session_id: "sess-2",
      worker_name: "parser",
      worker_record_id: "rec-s2",
      child_session_id: "child-s2",
    });
    const board = {
      ...baseBoard,
      session_id: "sess-1",
      workers: [
        {
          worker_id: "rec-s1",
          name: "parser",
          agent_type: "implementer",
          state: "delivered" as const,
          child_session_id: "child-s1",
          latest_job_id: "job-s1",
          round: 2,
          result_handle: "parser#2",
        },
      ],
    };

    expect(boardWorkerForTask(board, sess1Worker)?.worker_id).toBe("rec-s1");
    expect(boardWorkerForTask(board, sess2Worker)).toBeUndefined();

    const next = reconcileWorkersFromBoard([sess1Worker, sess2Worker], board);
    expect(next[0]).toMatchObject({ worker_record_id: "rec-s1", child_session_id: "child-s1", round: 2 });
    expect(next[1]).toBe(sess2Worker);
  });

  it("prefers an exact later ID match over an earlier weak name match", () => {
    const target = row("job-exact", {
      parent_session_id: "sess-1",
      worker_name: "parser",
      worker_record_id: "rec-exact",
    });
    const board = {
      ...baseBoard,
      session_id: "sess-1",
      workers: [
        {
          worker_id: "rec-other",
          name: "parser",
          agent_type: "implementer",
          state: "idle" as const,
          latest_job_id: "job-other",
        },
        {
          worker_id: "rec-exact",
          name: "parser-renamed",
          agent_type: "implementer",
          state: "working" as const,
          latest_job_id: "job-exact",
        },
      ],
    };

    expect(boardWorkerForTask(board, target)?.worker_id).toBe("rec-exact");
  });

  it("does not infer by name when board session_id or worker parent_session_id is missing", () => {
    const scopedWorker = row("job-a", { parent_session_id: "sess-1", worker_name: "parser" });
    const siblingSessionWorker = row("job-b", { parent_session_id: "sess-2", worker_name: "parser" });
    const unscopedWorker = row("job-c", { worker_name: "parser" });

    const boardWithoutSession = {
      ...baseBoard,
      workers: [{ name: "parser", agent_type: "implementer", state: "working" as const, worker_id: "rec-1" }],
    };
    expect(boardWorkerForTask(boardWithoutSession, scopedWorker)).toBeUndefined();
    expect(boardWorkerForTask(boardWithoutSession, siblingSessionWorker)).toBeUndefined();
    expect(boardWorkerForTask(boardWithoutSession, unscopedWorker)).toBeUndefined();

    const boardWithSession = {
      ...baseBoard,
      session_id: "sess-1",
      workers: [{ name: "parser", agent_type: "implementer", state: "working" as const, worker_id: "rec-1" }],
    };
    expect(boardWorkerForTask(boardWithSession, unscopedWorker)).toBeUndefined();
  });

  it("rejects name fallback on conflicting durable identifiers or ambiguous board rows", () => {
    const conflictingRecord = row("job-1", {
      parent_session_id: "sess-1",
      worker_name: "parser",
      worker_record_id: "rec-a",
    });
    const conflictingChild = row("job-2", {
      parent_session_id: "sess-1",
      worker_name: "parser",
      child_session_id: "child-a",
    });
    const singleBoard = {
      ...baseBoard,
      session_id: "sess-1",
      workers: [
        {
          name: "parser",
          agent_type: "implementer",
          state: "working" as const,
          worker_id: "rec-b",
          child_session_id: "child-b",
        },
      ],
    };
    expect(boardWorkerForTask(singleBoard, conflictingRecord)).toBeUndefined();
    expect(boardWorkerForTask(singleBoard, conflictingChild)).toBeUndefined();

    const ambiguousBoard = {
      ...baseBoard,
      session_id: "sess-1",
      workers: [
        { name: "parser", agent_type: "implementer", state: "working" as const, worker_id: "rec-1" },
        { name: "parser", agent_type: "implementer", state: "idle" as const, worker_id: "rec-2" },
      ],
    };
    const nameOnlyWorker = row("job-3", { parent_session_id: "sess-1", worker_name: "parser" });
    expect(boardWorkerForTask(ambiguousBoard, nameOnlyWorker)).toBeUndefined();
  });

  it("allows name-only match when demonstrably scoped to the same parent session and preserves historical rounds", () => {
    const historicalRound = row("job-r1", {
      parent_session_id: "sess-1",
      worker_name: "parser",
      round: 1,
    });
    const latestRound = row("job-r2", {
      parent_session_id: "sess-1",
      worker_name: "parser",
      round: 2,
    });
    const board = {
      ...baseBoard,
      session_id: "sess-1",
      workers: [
        {
          worker_id: "rec-1",
          name: "parser",
          agent_type: "implementer",
          state: "delivered" as const,
          child_session_id: "child-1",
          latest_job_id: "job-r2",
          round: 2,
          result_handle: "parser#2",
        },
      ],
    };

    const next = reconcileWorkersFromBoard([historicalRound, latestRound], board);
    expect(next[0]).toMatchObject({
      id: "job-r1",
      worker_record_id: "rec-1",
      child_session_id: "child-1",
      round: 1,
    });
    expect(next[0]?.result_handle).toBeUndefined();
    expect(next[1]).toMatchObject({
      id: "job-r2",
      worker_record_id: "rec-1",
      child_session_id: "child-1",
      round: 2,
      result_handle: "parser#2",
    });
  });

  it("does not copy a previous round's result disposition onto a newer running round", () => {
    const runningRound2 = row("job-r2", {
      parent_session_id: "sess-1",
      worker_record_id: "rec-1",
      worker_name: "parser",
      status: "running",
      round: 2,
    });
    const boardWithRound1Result = {
      ...baseBoard,
      session_id: "sess-1",
      workers: [
        {
          worker_id: "rec-1",
          name: "parser",
          agent_type: "implementer",
          state: "working" as const,
          child_session_id: "child-1",
          round: 1,
          result_handle: "parser#1",
          result_disposition: "shelved" as const,
          shelve_reason: "superseded",
        },
      ],
    };

    // The same old board arrives more than once while round 2 runs.
    let rows = [runningRound2];
    for (let read = 0; read < 2; read++) {
      rows = reconcileWorkersFromBoard(rows, boardWithRound1Result);
      expect(rows[0]?.round).toBe(2);
      expect(rows[0]?.result_handle).toBeUndefined();
      expect(rows[0]?.result_disposition).toBeUndefined();
      expect(rows[0]?.shelve_reason).toBeUndefined();
    }

    const [finished] = reconcileWorkersFromBoard(rows, {
      ...boardWithRound1Result,
      workers: [{ ...boardWithRound1Result.workers[0]!, round: 2, result_handle: "parser#2", shelve_reason: "" }],
    });
    expect(finished).toMatchObject({ round: 2, result_handle: "parser#2", result_disposition: "shelved" });
  });
});
