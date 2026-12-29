import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  BOARD_COALESCE_MS,
  createBoardCoalescer,
  createStoreBoardCoalescer,
} from "./board-sync.ts";
import { createAppStore } from "./app-state.ts";
import type { BoardView } from "../api/types.ts";

const snapshot = (n: number): BoardView =>
  ({
    project_id: "proj-1",
    pack_content_hash: `v${n}`,
  }) as unknown as BoardView;

describe("createBoardCoalescer", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("coalesces burst board events into one apply after quiet period", () => {
    const applied: BoardView[] = [];
    const coalescer = createBoardCoalescer((s) => applied.push(s));

    coalescer.schedule({ snapshot: snapshot(1) } as never);
    vi.advanceTimersByTime(100);
    coalescer.schedule({ snapshot: snapshot(2) } as never);
    vi.advanceTimersByTime(100);
    coalescer.schedule({ snapshot: snapshot(3) } as never);

    expect(applied).toHaveLength(0);
    vi.advanceTimersByTime(BOARD_COALESCE_MS - 1);
    expect(applied).toHaveLength(0);
    vi.advanceTimersByTime(1);
    expect(applied).toHaveLength(1);
    expect(applied[0]?.pack_content_hash).toBe("v3");
  });

  it("store coalescer writes latest snapshot to app state", () => {
    const appStore = createAppStore();
    const coalescer = createStoreBoardCoalescer(appStore.actions);
    coalescer.schedule({ snapshot: snapshot(1) } as never);
    vi.advanceTimersByTime(100);
    coalescer.schedule({ snapshot: snapshot(2) } as never);
    vi.advanceTimersByTime(BOARD_COALESCE_MS);
    expect(appStore.state.board?.pack_content_hash).toBe("v2");
  });

  it("cancel clears pending snapshot", () => {
    const applied: BoardView[] = [];
    const coalescer = createBoardCoalescer((s) => applied.push(s));
    coalescer.schedule({ snapshot: snapshot(1) } as never);
    coalescer.cancel();
    vi.advanceTimersByTime(BOARD_COALESCE_MS);
    expect(applied).toHaveLength(0);
  });

  it("drops a waiting board event when a newer refresh is accepted first, and applies an event scheduled after refresh", () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({ id: "sess-1", project_id: "proj-1" } as never);
    appStore.actions.setWorkers([
      {
        id: "job-1",
        parent_session_id: "sess-1",
        worker_name: "builder",
        round: 1,
        status: "running",
      } as never,
    ]);
    const coalescer = createStoreBoardCoalescer(appStore.actions, appStore.state);

    const oldEventBoard = {
      project_id: "proj-1",
      session_id: "sess-1",
      pack_content_hash: "old-event",
      active_workflow_run: { id: "wf-old", status: "running" },
      workers: [{ latest_job_id: "job-1", name: "builder", round: 1, result_handle: "res-old" }],
    } as unknown as BoardView;
    const refreshBoard = {
      project_id: "proj-1",
      session_id: "sess-1",
      pack_content_hash: "newer-refresh",
      active_workflow_run: { id: "wf-new", status: "completed" },
      workers: [{ latest_job_id: "job-1", name: "builder", round: 2, result_handle: "res-new" }],
    } as unknown as BoardView;
    const postRefreshEventBoard = {
      project_id: "proj-1",
      session_id: "sess-1",
      pack_content_hash: "post-refresh-event",
      active_workflow_run: { id: "wf-after", status: "running" },
      workers: [{ latest_job_id: "job-1", name: "builder", round: 3, result_handle: "res-after" }],
    } as unknown as BoardView;

    // Order 1: event waits 200ms while a newer refresh is accepted -> waiting event must be dropped.
    coalescer.schedule({ snapshot: oldEventBoard } as never);
    vi.advanceTimersByTime(100);
    appStore.actions.setBoardSnapshot(
      "sess-1",
      appStore.state.sessionViewEpoch,
      appStore.state.boardEventEpoch,
      appStore.state.workerEventEpochs["sess-1"] ?? 0,
      refreshBoard,
    );
    expect(appStore.state.board?.pack_content_hash).toBe("newer-refresh");
    expect(appStore.state.activeWorkflowRun?.id).toBe("wf-new");
    expect(appStore.state.workers[0]?.result_handle).toBe("res-new");

    vi.advanceTimersByTime(BOARD_COALESCE_MS);
    expect(appStore.state.board?.pack_content_hash).toBe("newer-refresh");
    expect(appStore.state.activeWorkflowRun?.id).toBe("wf-new");
    expect(appStore.state.workers[0]?.result_handle).toBe("res-new");

    // Order 2: refresh is accepted first, then a newer event arrives -> event must apply.
    coalescer.schedule({ snapshot: postRefreshEventBoard } as never);
    vi.advanceTimersByTime(BOARD_COALESCE_MS);
    expect(appStore.state.board?.pack_content_hash).toBe("post-refresh-event");
    expect(appStore.state.activeWorkflowRun?.id).toBe("wf-after");
    expect(appStore.state.workers[0]?.result_handle).toBe("res-after");
  });
});
