import { describe, expect, it } from "vitest";
import type { BoardView, WorkerTask } from "../../api/types.ts";
import { toolApprovalFixture } from "../checkpoint/approval-test-fixtures.ts";
import type { PendingCheckpoint } from "../checkpoint/checkpoint-model.ts";
import { workersTabBadge } from "./worker-badge-model.ts";

function task(overrides: Partial<WorkerTask> & Pick<WorkerTask, "id">): WorkerTask {
  return {
    parent_session_id: "root-1",
    label: "implementer",
    agent_type: "implementer",
    status: "complete",
    created_at: "2026-12-01T00:00:00Z",
    ...overrides,
  };
}

function boardOf(workers: NonNullable<BoardView["workers"]>): BoardView {
  return {
    session_id: "root-1",
    project_id: "proj-1",
    workers,
  } as unknown as BoardView;
}

describe("worker-badge-model", () => {
  it("counts a grandchild worker's pending human checkpoint as '1 need you'", () => {
    const child = task({
      label: "audit",
      id: "job-child",
      worker_record_id: "rec-child",
      worker_name: "audit",
      child_session_id: "child-1",
      status: "running",
    });
    const grandchild = task({
      label: "sub-audit",
      id: "job-grandchild",
      worker_record_id: "rec-grandchild",
      worker_name: "sub-audit",
      parent_session_id: "child-1",
      parent_worker_name: "audit",
      child_session_id: "grandchild-1",
      status: "running",
    });
    const checkpoints: PendingCheckpoint[] = [
      {
        checkpointId: "cp-gc",
        sessionId: "grandchild-1",
        kind: "tool_approval",
        status: "pending",
        issuedAt: "2026-12-01T00:01:00Z",
        tool_approval: toolApprovalFixture({ command: "git status" }),
      },
    ];

    expect(workersTabBadge([child, grandchild], checkpoints)).toEqual({
      kind: "need_you",
      count: 1,
      label: "1 need you",
      active: true,
    });
  });

  it("counts an asking worker as running, never as 'need you'", () => {
    const asking = task({
      label: "scout",
      id: "job-ask",
      worker_record_id: "rec-ask",
      worker_name: "scout",
      child_session_id: "child-ask",
      status: "waiting",
    });
    const board = boardOf([
      {
        worker_id: "rec-ask",
        name: "scout",
        agent_type: "implementer",
        child_session_id: "child-ask",
        latest_job_id: "job-ask",
        state: "asking",
      } as NonNullable<BoardView["workers"]>[number],
    ]);
    expect(workersTabBadge([asking], [], board)).toEqual({
      kind: "running",
      count: 1,
      label: "1 running",
      active: false,
    });
  });

  it("counts held jobs and completed jobs with open overlays as neither running nor need you", () => {
    const held = task({
      label: "paused-worker",
      id: "job-held",
      worker_record_id: "rec-held",
      worker_name: "paused-worker",
      status: "held",
    });
    const openOverlay = task({
      label: "open-worker",
      id: "job-open",
      worker_record_id: "rec-open",
      worker_name: "open-worker",
      status: "complete",
      merge_status: "pending",
      scope: { mode: "write" },
    });
    const waiting = task({
      label: "waiting-worker",
      id: "job-wait",
      worker_record_id: "rec-wait",
      worker_name: "waiting-worker",
      status: "waiting",
    });
    const board = boardOf([
      {
        worker_id: "rec-held",
        name: "paused-worker",
        agent_type: "implementer",
        latest_job_id: "job-held",
        state: "idle",
      } as NonNullable<BoardView["workers"]>[number],
      {
        worker_id: "rec-open",
        name: "open-worker",
        agent_type: "implementer",
        latest_job_id: "job-open",
        state: "delivered",
      } as NonNullable<BoardView["workers"]>[number],
      {
        worker_id: "rec-wait",
        name: "waiting-worker",
        agent_type: "implementer",
        latest_job_id: "job-wait",
        state: "waiting",
      } as NonNullable<BoardView["workers"]>[number],
    ]);
    expect(workersTabBadge([held, openOverlay, waiting], [], board)).toBeUndefined();
  });

  it("counts held jobs and completed jobs with open overlays as neither when no board row exists", () => {
    const held = task({
      label: "Worker",
      id: "job-held-no-board",
      worker_record_id: "rec-held-no-board",
      status: "held",
    });
    const openOverlay = task({
      label: "Worker",
      id: "job-open-no-board",
      worker_record_id: "rec-open-no-board",
      status: "complete",
      merge_status: "pending",
      scope: { mode: "write" },
    });
    expect(workersTabBadge([held, openOverlay], [])).toBeUndefined();
  });

  it("collapses two rounds of the same worker record into one running count", () => {
    const r1 = task({
      label: "Worker",
      id: "job-r1",
      worker_record_id: "rec-1",
      round: 1,
      status: "complete",
    });
    const r2 = task({
      label: "Worker",
      id: "job-r2",
      worker_record_id: "rec-1",
      round: 2,
      status: "running",
      created_at: "2026-12-01T00:05:00Z",
    });
    expect(workersTabBadge([r1, r2], [])).toEqual({
      kind: "running",
      count: 1,
      label: "1 running",
      active: false,
    });
  });

  it("excludes a completed worker when the board snapshot still lags with state 'working'", () => {
    const alpha = task({
      label: "alpha",
      id: "job-alpha",
      worker_record_id: "rec-alpha",
      worker_name: "alpha",
      round: 1,
      status: "complete",
      result_disposition: "open",
    });
    const beta = task({
      label: "beta",
      id: "job-beta",
      worker_record_id: "rec-beta",
      worker_name: "beta",
      round: 1,
      status: "running",
    });
    const staleBoard = boardOf([
      {
        worker_id: "rec-alpha",
        name: "alpha",
        agent_type: "implementer",
        latest_job_id: "job-alpha",
        state: "working",
      } as NonNullable<BoardView["workers"]>[number],
      {
        worker_id: "rec-beta",
        name: "beta",
        agent_type: "implementer",
        latest_job_id: "job-beta",
        state: "working",
      } as NonNullable<BoardView["workers"]>[number],
    ]);

    expect(workersTabBadge([alpha, beta], [], staleBoard)).toEqual({
      kind: "running",
      count: 1,
      label: "1 running",
      active: false,
    });
  });

  it("excludes failed and canceled workers even when a stale board row says 'working' or 'asking'", () => {
    const failed = task({
      label: "failed-worker",
      id: "job-failed",
      worker_record_id: "rec-failed",
      worker_name: "failed-worker",
      status: "failed",
    });
    const canceled = task({
      label: "canceled-worker",
      id: "job-canceled",
      worker_record_id: "rec-canceled",
      worker_name: "canceled-worker",
      status: "canceled",
    });
    const staleBoard = boardOf([
      {
        worker_id: "rec-failed",
        name: "failed-worker",
        agent_type: "implementer",
        latest_job_id: "job-failed",
        state: "working",
      } as NonNullable<BoardView["workers"]>[number],
      {
        worker_id: "rec-canceled",
        name: "canceled-worker",
        agent_type: "implementer",
        latest_job_id: "job-canceled",
        state: "asking",
      } as NonNullable<BoardView["workers"]>[number],
    ]);

    expect(workersTabBadge([failed, canceled], [], staleBoard)).toBeUndefined();
  });

  it("counts a newly running Round 2 job even when the board still holds Round 1's 'delivered' state", () => {
    const r1 = task({
      label: "reviewer",
      id: "job-r1",
      worker_record_id: "rec-reviewer",
      worker_name: "reviewer",
      round: 1,
      status: "complete",
    });
    const r2 = task({
      label: "reviewer",
      id: "job-r2",
      worker_record_id: "rec-reviewer",
      worker_name: "reviewer",
      round: 2,
      status: "running",
      created_at: "2026-12-01T00:05:00Z",
    });
    const staleBoard = boardOf([
      {
        worker_id: "rec-reviewer",
        name: "reviewer",
        agent_type: "implementer",
        latest_job_id: "job-r1",
        round: 1,
        state: "delivered",
      } as NonNullable<BoardView["workers"]>[number],
    ]);

    expect(workersTabBadge([r1, r2], [], staleBoard)).toEqual({
      kind: "running",
      count: 1,
      label: "1 running",
      active: false,
    });
  });
});
