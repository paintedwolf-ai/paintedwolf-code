import { describe, expect, it } from "vitest";
import type { BoardView, WorkerTask } from "../../api/types.ts";
import { toolApprovalFixture } from "../checkpoint/approval-test-fixtures.ts";
import type { PendingCheckpoint } from "../checkpoint/checkpoint-model.ts";
import { runningWorkerCount, workersTabBadge } from "./worker-badge-model.ts";

function task(overrides: Partial<WorkerTask> & Pick<WorkerTask, "id">): WorkerTask {
  return {
    parent_session_id: "root-1",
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

describe("worker-badge-model (D6)", () => {
  it("counts a grandchild worker's pending human checkpoint as '1 need you'", () => {
    const child = task({
      id: "job-child",
      worker_record_id: "rec-child",
      worker_name: "audit",
      child_session_id: "child-1",
      status: "running",
    });
    const grandchild = task({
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

    expect(runningWorkerCount([asking], board)).toBe(1);
    expect(workersTabBadge([asking], [], board)).toEqual({
      kind: "running",
      count: 1,
      label: "1 running",
      active: false,
    });
  });

  it("counts held jobs and completed jobs with open overlays as neither running nor need you", () => {
    const held = task({
      id: "job-held",
      worker_record_id: "rec-held",
      worker_name: "paused-worker",
      status: "held",
    });
    const openOverlay = task({
      id: "job-open",
      worker_record_id: "rec-open",
      worker_name: "open-worker",
      status: "complete",
      merge_status: "pending",
      scope: { mode: "write" },
    });
    const waiting = task({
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

    expect(runningWorkerCount([held, openOverlay, waiting], board)).toBe(0);
    expect(workersTabBadge([held, openOverlay, waiting], [], board)).toBeUndefined();
  });

  it("counts held jobs and completed jobs with open overlays as neither when no board row exists", () => {
    const held = task({
      id: "job-held-no-board",
      worker_record_id: "rec-held-no-board",
      status: "held",
    });
    const openOverlay = task({
      id: "job-open-no-board",
      worker_record_id: "rec-open-no-board",
      status: "complete",
      merge_status: "pending",
      scope: { mode: "write" },
    });
    expect(runningWorkerCount([held, openOverlay])).toBe(0);
    expect(workersTabBadge([held, openOverlay], [])).toBeUndefined();
  });

  it("collapses two rounds of the same worker record into one running count", () => {
    const r1 = task({
      id: "job-r1",
      worker_record_id: "rec-1",
      round: 1,
      status: "complete",
    });
    const r2 = task({
      id: "job-r2",
      worker_record_id: "rec-1",
      round: 2,
      status: "running",
      created_at: "2026-12-01T00:05:00Z",
    });
    expect(runningWorkerCount([r1, r2])).toBe(1);
    expect(workersTabBadge([r1, r2], [])).toEqual({
      kind: "running",
      count: 1,
      label: "1 running",
      active: false,
    });
  });
});
