import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  BOARD_COALESCE_MS,
  createBoardCoalescer,
  createStoreBoardCoalescer,
} from "./board-sync.ts";
import { createAppStore } from "./app-state.ts";
import { refreshBoardSnapshot } from "../chat/actions/board-actions.ts";
import { refreshGitStatus } from "../chat/actions/git-status-reads.ts";
import { stubClient } from "../test/client-fixture.ts";
import { gitChangesPage, gitStatusSummary, gitWorkspaceStatus } from "../test/git-status-fixture.ts";
import type { BoardView, Project } from "../api/types.ts";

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

  it.each(["read", "event"])("keeps newer workflow waits and recoveries across an older board %s", async (source) => {
    const store = createAppStore();
    store.actions.setCurrentSession({ id: "sess-1", project_id: "proj-1" } as never);
    const coalescer = createStoreBoardCoalescer(store.actions, store.state);
    const running = {
      id: "run", session_id: "sess-1", revision: 3, status: "running",
      ui: { current_phase_label: "Build" },
    } as NonNullable<BoardView["active_workflow_run"]>;
    store.actions.setWorkflowState("sess-1", store.state.sessionViewEpoch, {
      activeWorkflowRun: running, workflowRuns: [running], workflowCatalog: [], blueprints: [],
    });
    for (const waiting of [true, false]) {
      const older = {
        ...snapshot(waiting ? 1 : 2),
        session_id: "sess-1",
        active_workflow_run: store.state.activeWorkflowRun,
      };
      const client = stubClient({ getBoard: async () => older });
      const read = source === "read"
        ? refreshBoardSnapshot(store, client, "/project", [], "sess-1")
        : coalescer.schedule({ snapshot: older } as never);
      store.actions.applyWorkflowRunEvent(waiting
        ? { workflow_run_id: running.id, run_unread: true }
        : { run: running });
      coalescer.flush();
      await read;
      expect(store.state.board?.pack_content_hash).toBe(older.pack_content_hash);
      for (const run of [store.state.activeWorkflowRun, store.state.workflowRuns[0]]) {
        expect(run?.ui?.waits_for_unread).toBe(waiting ? "run" : undefined);
      }
    }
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
      workers: [{ latest_job_id: "job-1", name: "builder", round: 1, result_handle: "res-new" }],
    } as unknown as BoardView;
    const postRefreshEventBoard = {
      project_id: "proj-1",
      session_id: "sess-1",
      pack_content_hash: "post-refresh-event",
      active_workflow_run: { id: "wf-after", status: "running" },
      workers: [{ latest_job_id: "job-1", name: "builder", round: 1, result_handle: "res-after" }],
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

  it("rejects a refresh requested before a waiting event arrives and keeps the event after 200ms", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({ id: "sess-1", project_id: "proj-1" } as never);
    const projects = [{ id: "proj-1", roots: [{ path: "/repo", is_primary: true }] }] as Project[];
    const coalescer = createStoreBoardCoalescer(appStore.actions, appStore.state);

    let resolveBoard!: (board: BoardView) => void;
    const client = stubClient({
      getBoard: vi.fn(
        () =>
          new Promise<BoardView>((resolve) => {
            resolveBoard = resolve;
          }),
      ),
    });

    const staleRefreshBoard = {
      project_id: "proj-1",
      session_id: "sess-1",
      pack_content_hash: "stale-refresh",
    } as unknown as BoardView;
    const liveEventBoard = {
      project_id: "proj-1",
      session_id: "sess-1",
      pack_content_hash: "live-event",
    } as unknown as BoardView;

    // 1. Refresh is requested first and held in flight.
    const loadPromise = refreshBoardSnapshot(appStore, client, "/repo", projects, "sess-1");
    expect(appStore.state.boardLoad.state).toBe("loading");

    // 2. Newer board event arrives while the refresh is in flight.
    coalescer.schedule({ snapshot: liveEventBoard } as never);

    // 3. Held refresh answer resolves before the 200ms debounce finishes.
    resolveBoard(staleRefreshBoard);
    await loadPromise;
    expect(appStore.state.board?.pack_content_hash).toBeUndefined();
    expect(appStore.state.boardLoad.state).not.toBe("loading");

    // 4. 200ms passes -> the waiting event applies and stays.
    vi.advanceTimersByTime(BOARD_COALESCE_MS);
    expect(appStore.state.board?.pack_content_hash).toBe("live-event");
    expect(appStore.state.boardLoad.state).toBe("loaded");
  });

  it("does not leave boardLoad stuck on loading when a waiting event is cancelled", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({ id: "sess-1", project_id: "proj-1" } as never);
    const projects = [{ id: "proj-1", roots: [{ path: "/repo", is_primary: true }] }] as Project[];
    const coalescer = createStoreBoardCoalescer(appStore.actions, appStore.state);

    let rejectBoard!: (err: Error) => void;
    const client = stubClient({
      getBoard: vi.fn(
        () =>
          new Promise<BoardView>((_resolve, reject) => {
            rejectBoard = reject;
          }),
      ),
    });

    const loadPromise = refreshBoardSnapshot(appStore, client, "/repo", projects, "sess-1");
    expect(appStore.state.boardLoad.state).toBe("loading");

    coalescer.schedule({
      snapshot: { project_id: "proj-1", session_id: "sess-1", pack_content_hash: "pending" } as unknown as BoardView,
    } as never);

    rejectBoard(new Error("network drop"));
    await expect(loadPromise).rejects.toThrow("network drop");

    coalescer.cancel();
    expect(appStore.state.boardLoad.state).not.toBe("loading");
  });

  it("lets an in-flight git status read still finish with its answer when a board event is scheduled", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({ id: "sess-1", project_id: "proj-1" } as never);
    const coalescer = createStoreBoardCoalescer(appStore.actions, appStore.state);

    const ws = gitWorkspaceStatus({ repo_id: "repo-1", branch: "main", dirty: true, unstaged_count: 1, changed_count: 1 });
    const summary = gitStatusSummary(ws);
    const changes = gitChangesPage(ws);
    let resolveFirstSummary!: (v: typeof summary) => void;
    const firstSummary = new Promise<typeof summary>((resolve) => {
      resolveFirstSummary = resolve;
    });
    const getGitStatus = vi
      .fn()
      .mockReturnValueOnce(firstSummary)
      .mockResolvedValue(summary);
    const listGitChanges = vi.fn().mockResolvedValue(changes);
    const client = stubClient({ getGitStatus, listGitChanges });

    const gitPromise = refreshGitStatus(appStore, client, "proj-1", "sess-1", {
      refreshSet: false,
      repoId: "repo-1",
    });
    for (let i = 0; i < 4 && getGitStatus.mock.calls.length === 0; i++) {
      await Promise.resolve();
    }
    expect(getGitStatus).toHaveBeenCalledTimes(1);

    // Board event arrives while the git read is in flight.
    coalescer.schedule({
      snapshot: { project_id: "proj-1", session_id: "sess-1", pack_content_hash: "live" } as unknown as BoardView,
    } as never);

    resolveFirstSummary(summary);
    const result = await gitPromise;
    expect(result?.available).toBe(true);
    expect(result?.repo_id).toBe("repo-1");
    expect(appStore.state.gitStatus.state).toBe("loaded");
    expect(getGitStatus).toHaveBeenCalledTimes(2);
    coalescer.cancel();
  });

  it("ignores non-active-session board events so they do not overwrite the active session waiting slot", () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({ id: "sess-A", project_id: "proj-1" } as never);
    const coalescer = createStoreBoardCoalescer(appStore.actions, appStore.state);

    const boardA = {
      project_id: "proj-1",
      session_id: "sess-A",
      pack_content_hash: "board-A",
    } as unknown as BoardView;
    const boardB = {
      project_id: "proj-1",
      session_id: "sess-B",
      pack_content_hash: "board-B",
    } as unknown as BoardView;

    coalescer.schedule({ snapshot: boardA } as never);
    vi.advanceTimersByTime(100);
    coalescer.schedule({ snapshot: boardB } as never);
    vi.advanceTimersByTime(BOARD_COALESCE_MS);

    expect(appStore.state.board?.pack_content_hash).toBe("board-A");
  });

  it("does not let a waiting board snapshot replace a newer workflow run applied during the wait", () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({ id: "sess-1", project_id: "proj-1" } as never);
    const coalescer = createStoreBoardCoalescer(appStore.actions, appStore.state);

    const olderRun = {
      id: "run-1",
      session_id: "sess-1",
      revision: 2,
      status: "running",
    };
    const newerRun = {
      id: "run-1",
      session_id: "sess-1",
      revision: 3,
      status: "completed",
    };

    coalescer.schedule({
      snapshot: {
        project_id: "proj-1",
        session_id: "sess-1",
        pack_content_hash: "board-old-run",
        active_workflow_run: olderRun,
      } as unknown as BoardView,
    } as never);

    appStore.actions.applyWorkflowRunEvent({ run: newerRun } as never);
    appStore.actions.setWorkflowState("sess-1", appStore.state.sessionViewEpoch, {
      activeWorkflowRun: newerRun as never,
      workflowRuns: [newerRun as never],
      workflowCatalog: [],
      blueprints: [],
    });

    vi.advanceTimersByTime(BOARD_COALESCE_MS);

    expect(appStore.state.board?.pack_content_hash).toBe("board-old-run");
    expect(appStore.state.activeWorkflowRun?.revision).toBe(3);
    expect(appStore.state.activeWorkflowRun?.status).toBe("completed");
  });

  describe("a workflow refetch while a board waits", () => {
    const run = (id: string, revision = 1) =>
      ({ id, session_id: "sess-1", revision, status: "running" }) as never;
    const board = (activeRun: unknown) => ({
      snapshot: {
        project_id: "proj-1", session_id: "sess-1", pack_content_hash: "waited",
        active_workflow_run: activeRun,
      },
    }) as never;
    const setup = () => {
      const appStore = createAppStore();
      appStore.actions.setCurrentSession({ id: "sess-1", project_id: "proj-1" } as never);
      const refetch = (active: unknown, runs: unknown[]) =>
        appStore.actions.setWorkflowState("sess-1", appStore.state.sessionViewEpoch, {
          activeWorkflowRun: active as never, workflowRuns: runs as never,
          workflowCatalog: [], blueprints: [],
        });
      refetch(run("run-a"), [run("run-a")]);
      return { appStore, refetch, coalescer: createStoreBoardCoalescer(appStore.actions, appStore.state) };
    };

    it("keeps the run it selected and still takes the rest of the board", () => {
      const { appStore, refetch, coalescer } = setup();
      coalescer.schedule(board(run("run-a", 2)));
      refetch(run("run-b"), [run("run-a", 2), run("run-b")]);
      vi.advanceTimersByTime(BOARD_COALESCE_MS);
      expect(appStore.state.activeWorkflowRun?.id).toBe("run-b");
      expect(appStore.state.board?.pack_content_hash).toBe("waited");
      expect(appStore.state.board?.active_workflow_run?.id).toBe("run-b");
    });

    it("selects the run a board names although that run reported while the board waited", () => {
      const { appStore, coalescer } = setup();
      coalescer.schedule(board(run("run-c")));
      appStore.actions.applyWorkflowRunEvent({ run: run("run-c", 2) } as never);
      vi.advanceTimersByTime(BOARD_COALESCE_MS);
      expect(appStore.state.activeWorkflowRun).toMatchObject({ id: "run-c", revision: 2 });
    });

    it("still takes a run that the refetch did not know yet", () => {
      const { appStore, refetch, coalescer } = setup();
      coalescer.schedule(board(run("run-c")));
      refetch(run("run-b"), [run("run-a"), run("run-b")]);
      vi.advanceTimersByTime(BOARD_COALESCE_MS);
      expect(appStore.state.activeWorkflowRun?.id).toBe("run-c");
    });
  });
});
