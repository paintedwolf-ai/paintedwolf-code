import { afterEach, describe, expect, it, vi } from "vitest";
import type { SourceChange, SourceChangesEvent, SourceDirListing } from "../../api/types.ts";
import { applySourceChangesEvent, requestSourceProjectionResync } from "./source-events.ts";
import { subscribeSourceHistoryInvalidation, subscribeSourceInvalidation } from "./source-invalidation.ts";
import { chatLocationsEpoch, recordChatLocations } from "./chat-locations.ts";
import { recordOutsideRoot } from "./outside-namespace.ts";
import { setBufferLiveHandlers } from "../documents/buffer-live.ts";
import { applyFilesBufferLoad, applyFilesBufferDraft } from "../documents/project-files-buffer-io.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "../documents/project-files-buffer-lifecycle.ts";
import { setSourceRefresh, SOURCE_REFRESH_IDLE_MS, SOURCE_REFRESH_MAX_WAIT_MS } from "./source-refresh.ts";
import {
  connectSourceTreeWorkspace,
  resetSourceTreeStoreForTests,
} from "../tree/source-tree-store.ts";

const WORKSPACE = "workspace-main";

function change(path: string, overrides: Partial<SourceChange> = {}): SourceChange {
  return {
    root_id: "r1",
    path,
    op: "write",
    origin: "agent",
    changed_at: new Date().toISOString(),
    ...overrides,
  };
}

function listing(dir: string, entries: SourceDirListing["entries"]): SourceDirListing {
  return {
    workspace_id: WORKSPACE,
    root_id: "r1",
    dir,
    watch_complete: true,
    entries,
  };
}

afterEach(() => {
  resetSourceTreeStoreForTests();
  recordChatLocations("outside-project", []);
  resetProjectFilesForTests();
  vi.useRealTimers();
});

describe("source-events", () => {
  it("resync refreshes previews and preserves dirty buffers despite incomplete path lists", () => {
    const projectId = "resync-project";
    const keys = ["preview.bin", "draft.txt"].map((path) => {
      const key = openFilesBuffer(projectId, { intent: "permanent", rootId: "r1", rootLabel: "repo", path });
      applyFilesBufferLoad(projectId, key, {
        file_id: "", version_id: "", workspace_id: WORKSPACE, workspace_kind: "project",
        path, content: "old", over_limit: false, writable: true, binary: path.endsWith(".bin"),
        size_bytes: 3, sha256: "old",
      });
      return key;
    });
    applyFilesBufferDraft(projectId, keys[1]!, "unsaved");
    const onClean = vi.fn();
    const onDirty = vi.fn();
    const onDelete = vi.fn();
    const onConfig = vi.fn();
    setBufferLiveHandlers(projectId, {
      onCleanDiskChange: onClean, onDirtyDiskChange: onDirty,
      onForeignDeleteDirty: onDelete, onFormatConfigChange: onConfig,
    });
    applySourceChangesEvent({
      project_id: projectId, workspace_id: WORKSPACE, workspace_kind: "project",
      resync: true, changes: [change("draft.txt", { op: "delete" })],
    });
    expect(onClean.mock.calls.map(([buf]) => buf.key)).toEqual([keys[0]]);
    expect(onDirty.mock.calls.map(([buf]) => buf.key)).toEqual([keys[1]]);
    expect(onDelete).not.toHaveBeenCalled();
    expect(onConfig).toHaveBeenCalledExactlyOnceWith("r1");
    setBufferLiveHandlers(projectId, null);
  });

  it("applies both sides of a rename", async () => {
    const projectId = "proj-1";

    const connection = connectSourceTreeWorkspace({
      projectId,
      workspaceId: WORKSPACE,
      browse: async (_rootId, dir) =>
        listing(dir, dir === "old" ? [{ name: "a.go", is_dir: false }] : []),
    });
    await connection.load("r1", "old");
    await connection.load("r1", "pkg");

    applySourceChangesEvent({
      project_id: projectId,
      workspace_id: WORKSPACE,
      workspace_kind: "project",
      resync: false,
      changes: [change("pkg/a.go", {
        op: "rename",
        from_path: "old/a.go",
        origin: "user",
        is_dir: false,
      })],
    });

    expect(connection.get("r1", "old")?.listing.entries).toEqual([]);
    expect(connection.get("r1", "pkg")?.listing.entries).toEqual([
      { name: "a.go", is_dir: false },
    ]);
    connection.disconnect();
  });

  it("publishes one projection update for a large host batch", async () => {
    const projectId = "proj-burst";
    const connection = connectSourceTreeWorkspace({
      projectId,
      workspaceId: WORKSPACE,
      browse: async (_rootId, dir) => listing(dir, []),
    });
    await connection.load("r1", ".");
    const listener = vi.fn();
    connection.subscribe(listener);
    applySourceChangesEvent({
      project_id: projectId,
      workspace_id: WORKSPACE,
      workspace_kind: "project",
      resync: false,
      changes: Array.from({ length: 51 }, (_, index) =>
        change(`file${index}.go`, { op: "create", is_dir: false })),
    });

    expect(listener).toHaveBeenCalledOnce();
    expect(connection.get("r1", ".")?.listing.entries).toHaveLength(51);
    connection.disconnect();
  });

  it("notifies open buffers while the Files surface is unmounted", () => {
    const projectId = "proj-buf";
    const key = openFilesBuffer(projectId, {
      intent: "permanent",
      rootId: "r1",
      rootLabel: "repo",
      path: "a.ts",
    });
    applyFilesBufferLoad(projectId, key, {
      file_id: "",
      version_id: "",
      workspace_id: WORKSPACE,
      workspace_kind: "project",
      path: "a.ts",
      content: "old",
      over_limit: false,
      writable: true,
      binary: false,
      size_bytes: 3,
      sha256: "sha-old",
    });
    const onClean = vi.fn();
    setBufferLiveHandlers(projectId, {
      onCleanDiskChange: onClean,
      onDirtyDiskChange: vi.fn(),
      onForeignDeleteDirty: vi.fn(),
    });

    applySourceChangesEvent({
      project_id: projectId,
      workspace_id: WORKSPACE,
      workspace_kind: "project",
      resync: false,
      changes: [change("a.ts", {
        origin: "user",
        after_sha256: "sha-new",
      })],
    });

    expect(onClean).toHaveBeenCalledOnce();
    setBufferLiveHandlers(projectId, null);
  });

  it("routes a worker overlay batch away from root projections", async () => {
    vi.useFakeTimers();
    const projectId = "proj-overlay";
    const connection = connectSourceTreeWorkspace({
      projectId,
      workspaceId: WORKSPACE,
      browse: async (_rootId, dir) => listing(dir, [{ name: "pkg", is_dir: true }]),
    });
    await connection.load("r1", ".");
    const projectionListener = vi.fn();
    connection.subscribe(projectionListener);
    const sourceRefresh = vi.fn().mockResolvedValue(undefined);
    setSourceRefresh(projectId, sourceRefresh);

    try {
      applySourceChangesEvent({
        project_id: projectId,
        workspace_id: "workspace-overlay",
        workspace_kind: "worker",
        resync: false,
        changes: [change("pkg/a.go", { worker_id: "job-1" })],
      });

      await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
      await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_MAX_WAIT_MS);
      expect(projectionListener).not.toHaveBeenCalled();
      expect(sourceRefresh).not.toHaveBeenCalled();
    } finally {
      setSourceRefresh(projectId, null);
      connection.disconnect();
    }
  });

  it("refreshes outside locations even when a change uses a known anchor", () => {
    const project = "outside-project";
    const outside = "outside-root";
    recordOutsideRoot(project, outside);
    recordChatLocations(project, [{
      id: "loc", root_id: outside, session_id: "chat", kind: "folder", anchor: "home/me/notes",
      path: "/home/me/notes", label: "notes", hidden: false, available: true,
    }]);
    const epoch = chatLocationsEpoch(project);
    applySourceChangesEvent({
      project_id: project, workspace_id: WORKSPACE, workspace_kind: "project", resync: false,
      changes: [change("home/me/notes/index.txt", { root_id: outside })],
    });
    expect(chatLocationsEpoch(project)).toBe(epoch + 1);
  });

  it("refreshes root-derived views once when promoted changes land", async () => {
    vi.useFakeTimers();
    const projectId = "proj-promote";
    const sourceRefresh = vi.fn().mockResolvedValue(undefined);
    setSourceRefresh(projectId, sourceRefresh);

    applySourceChangesEvent({
      project_id: projectId,
      workspace_id: WORKSPACE,
      workspace_kind: "project",
      resync: false,
      changes: [change("pkg/a.go", {
        worker_id: "job-1",
        after_sha256: "sha-landed",
      })],
    });

    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    expect(sourceRefresh).toHaveBeenCalledOnce();
    setSourceRefresh(projectId, null);
  });

  it("reloads watch coverage only for a resync or missed event reconciliation", async () => {
    vi.useFakeTimers();
    const refresh = vi.fn().mockResolvedValue(undefined);
    setSourceRefresh("coverage", refresh);
    const event = { project_id: "coverage", workspace_id: WORKSPACE, workspace_kind: "project" as const, changes: [], resync: false };
    applySourceChangesEvent(event);
    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    expect(refresh).toHaveBeenLastCalledWith({ watchCoverage: false });
    applySourceChangesEvent({ ...event, resync: true });
    applySourceChangesEvent(event);
    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    expect(refresh).toHaveBeenLastCalledWith({ watchCoverage: true });
    requestSourceProjectionResync("coverage");
    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    expect(refresh).toHaveBeenNthCalledWith(3, { watchCoverage: true });
    setSourceRefresh("coverage", null);
  });

  it("keeps an overlay buffer live and a root buffer untouched", () => {
    const projectId = "proj-two-views";
    const rootKey = openFilesBuffer(projectId, {
      intent: "permanent", rootId: "r1", rootLabel: "repo", path: "a.ts",
    });
    const overlayKey = openFilesBuffer(projectId, {
      intent: "permanent", rootId: "r1", rootLabel: "repo", path: "a.ts", jobId: "job-1",
    });
    for (const key of [rootKey, overlayKey]) {
      applyFilesBufferLoad(projectId, key, {
        file_id: "",
        version_id: "",
        workspace_id: key === overlayKey ? "workspace-overlay" : "workspace-project",
        workspace_kind: key === overlayKey ? "worker" : "project",
        path: "a.ts", content: "old", over_limit: false, writable: true,
        binary: false, size_bytes: 3, sha256: "sha-old",
      });
    }
    const onClean = vi.fn();
    setBufferLiveHandlers(projectId, {
      onCleanDiskChange: onClean,
      onDirtyDiskChange: vi.fn(),
      onForeignDeleteDirty: vi.fn(),
    });

    applySourceChangesEvent({
      project_id: projectId,
      workspace_id: "workspace-overlay",
      workspace_kind: "worker",
      resync: false,
      changes: [change("a.ts", {
        worker_id: "job-1",
        after_sha256: "sha-overlay",
      })],
    });

    expect(onClean).toHaveBeenCalledOnce();
    expect(onClean.mock.calls[0]?.[0]?.key).toBe(overlayKey);
    setBufferLiveHandlers(projectId, null);
  });

  it("I12: notifies content subscribers iff a project-workspace event has changes, resync, or git movement, and history subscribers on every project-workspace event", () => {
    let seed = 0x5eed1206;
    const next = () => {
      seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0;
      return seed >>> 16;
    };
    const pick = <T,>(items: readonly T[]): T => items[next() % items.length]!;

    const contentA = vi.fn();
    const contentB = vi.fn();
    const historyA = vi.fn();
    const historyB = vi.fn();
    const unsubContentA = subscribeSourceInvalidation(contentA);
    const unsubContentB = subscribeSourceInvalidation(contentB);
    const unsubHistoryA = subscribeSourceHistoryInvalidation(historyA);
    const unsubHistoryB = subscribeSourceHistoryInvalidation(historyB);

    let expectedContent = 0;
    let expectedHistory = 0;
    let coveredWorkerWithChanges = 0;
    let coveredProjectHistoryOnly = 0;
    let coveredProjectChanges = 0;
    let coveredProjectResync = 0;
    let coveredProjectGitChanged = 0;
    let coveredBlankProject = 0;
    try {
      // Explicit deterministic worker-with-changes control: never notifies content or history.
      applySourceChangesEvent({
        project_id: "proj-worker-control",
        workspace_id: "ws-worker",
        workspace_kind: "worker",
        resync: true,
        git_changed: true,
        changes: [change("src/worker-only.ts")],
      });
      expect(contentA).not.toHaveBeenCalled();
      expect(historyA).not.toHaveBeenCalled();

      for (let i = 0; i < 200; i++) {
        const projectId = pick(["proj-a", "proj-b", "  proj-c  ", "", "   "]);
        const workspaceKind = pick(["project", "worker"] as const);
        const workspaceId = workspaceKind === "project" ? pick([WORKSPACE, "ws-2"]) : "ws-worker";
        const changeCount = pick([0, 0, 0, 1, 2, 4]);
        const resync = next() % 4 === 0;
        const gitChanged = pick([undefined, false, true] as const);
        const event: SourceChangesEvent = {
          project_id: projectId,
          workspace_id: workspaceId,
          workspace_kind: workspaceKind,
          resync,
          ...(gitChanged === undefined ? {} : { git_changed: gitChanged }),
          changes: Array.from({ length: changeCount }, (_, idx) => change(`src/f${idx}.ts`)),
        };

        applySourceChangesEvent(event);

        const trimmedPid = projectId.trim();
        const isProject = Boolean(trimmedPid) && workspaceKind === "project";
        const hasContentSignal = changeCount > 0 || resync || gitChanged === true;
        if (!trimmedPid) coveredBlankProject += 1;
        if (trimmedPid && workspaceKind === "worker" && changeCount > 0) coveredWorkerWithChanges += 1;
        if (isProject && !hasContentSignal) coveredProjectHistoryOnly += 1;
        if (isProject && changeCount > 0) coveredProjectChanges += 1;
        if (isProject && resync) coveredProjectResync += 1;
        if (isProject && gitChanged === true) coveredProjectGitChanged += 1;
        if (isProject) {
          expectedHistory += 1;
          expect(historyA).toHaveBeenLastCalledWith({ projectId: trimmedPid, workspaceId });
        }
        if (isProject && hasContentSignal) {
          expectedContent += 1;
          expect(contentA).toHaveBeenLastCalledWith({ projectId: trimmedPid, workspaceId });
        }

        expect(contentA).toHaveBeenCalledTimes(expectedContent);
        expect(contentB).toHaveBeenCalledTimes(expectedContent);
        expect(historyA).toHaveBeenCalledTimes(expectedHistory);
        expect(historyB).toHaveBeenCalledTimes(expectedHistory);
      }

      expect(coveredWorkerWithChanges).toBeGreaterThan(0);
      expect(coveredProjectHistoryOnly).toBeGreaterThan(0);
      expect(coveredProjectChanges).toBeGreaterThan(0);
      expect(coveredProjectResync).toBeGreaterThan(0);
      expect(coveredProjectGitChanged).toBeGreaterThan(0);
      expect(coveredBlankProject).toBeGreaterThan(0);

      // Projection resync notifies both channels for non-blank project ids only.
      requestSourceProjectionResync("   ");
      expect(contentA).toHaveBeenCalledTimes(expectedContent);
      expect(historyA).toHaveBeenCalledTimes(expectedHistory);

      requestSourceProjectionResync("  proj-resync  ");
      expectedContent += 1;
      expectedHistory += 1;
      expect(contentA).toHaveBeenCalledTimes(expectedContent);
      expect(contentB).toHaveBeenCalledTimes(expectedContent);
      expect(historyA).toHaveBeenCalledTimes(expectedHistory);
      expect(historyB).toHaveBeenCalledTimes(expectedHistory);
      expect(contentA).toHaveBeenLastCalledWith({ projectId: "proj-resync" });
      expect(historyA).toHaveBeenLastCalledWith({ projectId: "proj-resync" });
    } finally {
      unsubContentA();
      unsubContentB();
      unsubHistoryA();
      unsubHistoryB();
    }
  });

  it("still runs chat locations and source refresh on a history-only event without invalidating content subscribers", async () => {
    vi.useFakeTimers();
    const project = "outside-project";
    const outside = "outside-root";
    recordOutsideRoot(project, outside);
    recordChatLocations(project, [{
      id: "loc", root_id: outside, session_id: "chat", kind: "folder", anchor: "home/me/notes",
      path: "/home/me/notes", label: "notes", hidden: false, available: true,
    }]);
    const refresh = vi.fn().mockResolvedValue(undefined);
    setSourceRefresh(project, refresh);

    const content = vi.fn();
    const history = vi.fn();
    const unsubContent = subscribeSourceInvalidation(content);
    const unsubHistory = subscribeSourceHistoryInvalidation(history);
    const epochBefore = chatLocationsEpoch(project);

    try {
      applySourceChangesEvent({
        project_id: project,
        workspace_id: WORKSPACE,
        workspace_kind: "project",
        resync: false,
        git_changed: false,
        changes: [],
      });

      expect(content).not.toHaveBeenCalled();
      expect(history).toHaveBeenCalledExactlyOnceWith({ projectId: project, workspaceId: WORKSPACE });
      expect(chatLocationsEpoch(project)).toBe(epochBefore + 1);

      await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
      expect(refresh).toHaveBeenCalledExactlyOnceWith({ watchCoverage: false });
    } finally {
      unsubContent();
      unsubHistory();
      setSourceRefresh(project, null);
    }
  });

  it("invalidates both content and history and requests watch-coverage refresh on a project resync event", async () => {
    vi.useFakeTimers();
    const project = "proj-watch-resync";
    const refresh = vi.fn().mockResolvedValue(undefined);
    setSourceRefresh(project, refresh);

    const content = vi.fn();
    const history = vi.fn();
    const unsubContent = subscribeSourceInvalidation(content);
    const unsubHistory = subscribeSourceHistoryInvalidation(history);

    try {
      applySourceChangesEvent({
        project_id: project,
        workspace_id: WORKSPACE,
        workspace_kind: "project",
        resync: true,
        git_changed: false,
        changes: [],
      });

      expect(content).toHaveBeenCalledExactlyOnceWith({ projectId: project, workspaceId: WORKSPACE });
      expect(history).toHaveBeenCalledExactlyOnceWith({ projectId: project, workspaceId: WORKSPACE });

      await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
      expect(refresh).toHaveBeenCalledExactlyOnceWith({ watchCoverage: true });
    } finally {
      unsubContent();
      unsubHistory();
      setSourceRefresh(project, null);
    }
  });

  it("coalesces rapid resync+ordinary events preserving watchCoverage and drains overlapping refresh cleanly", async () => {
    vi.useFakeTimers();
    const project = "proj-coalesce-overlap";
    let resolveFirst!: () => void;
    const refresh = vi.fn()
      .mockImplementationOnce(() => new Promise<void>((r) => { resolveFirst = r; }))
      .mockResolvedValueOnce(undefined);
    setSourceRefresh(project, refresh);

    try {
      // Rapid resync=true followed by resync=false within debounce window must preserve watchCoverage: true.
      applySourceChangesEvent({
        project_id: project,
        workspace_id: WORKSPACE,
        workspace_kind: "project",
        resync: true,
        git_changed: false,
        changes: [],
      });
      applySourceChangesEvent({
        project_id: project,
        workspace_id: WORKSPACE,
        workspace_kind: "project",
        resync: false,
        git_changed: false,
        changes: [],
      });

      await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
      expect(refresh).toHaveBeenCalledTimes(1);
      expect(refresh).toHaveBeenNthCalledWith(1, { watchCoverage: true });

      // A new event arrives while the first async refresh is still in flight.
      applySourceChangesEvent({
        project_id: project,
        workspace_id: WORKSPACE,
        workspace_kind: "project",
        resync: false,
        git_changed: false,
        changes: [],
      });
      resolveFirst();
      await Promise.resolve();
      await Promise.resolve();
      await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
      expect(refresh).toHaveBeenCalledTimes(2);
      expect(refresh).toHaveBeenNthCalledWith(2, { watchCoverage: false });
    } finally {
      setSourceRefresh(project, null);
    }
  });
});
