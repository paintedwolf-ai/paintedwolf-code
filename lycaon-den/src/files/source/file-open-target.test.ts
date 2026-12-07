import { afterEach, describe, expect, it, vi } from "vitest";
import {
  registerOpenSourceProjectLookup,
  registerOpenSourceSink,
  resetOpenSourceForTests,
  type SourceNavigationRequest,
} from "../../platform/navigation/open-source.ts";
import {
  fileOpenTarget,
  isWorkerFileBuffer,
  openVerifiedFileTarget,
  resolveLegacyLiveCandidates,
  workerFileTargetFromBuffer,
} from "./file-open-target.ts";
const roots = [{ id: "main", path: "/repo" }, { id: "other", path: "/other" }];
const file = { kind: "text" as const, rootId: "other", path: "src/a.ts", sourcePresent: true };
describe("file destination targets", () => {
  afterEach(() => {
    resetOpenSourceForTests();
  });
  it("uses the buffer's resolved root and preserves its line", () => {
    expect(fileOpenTarget(file, roots, 28)).toMatchObject({ absolutePath: "/other/src/a.ts", line: 28, unavailable: undefined });
  });
  it("does not reinterpret worker files or missing roots as primary checkout files", () => {
    expect(fileOpenTarget({ ...file, rootId: "missing" }, roots)?.unavailable).toContain("unavailable");
  });
  it("disables absent files and omits composed documents with no disk target", () => {
    expect(fileOpenTarget({ ...file, kind: "walk" }, roots)).toBeNull();
  });
  it("resolves bare root folder '.' for legacy activities with and without worktrees", async () => {
    const browseProjectSource = vi.fn(async () => ({ entries: [{ name: "src", is_dir: true }] }));
    const plain = await resolveLegacyLiveCandidates({
      client: { browseProjectSource } as unknown as Parameters<typeof resolveLegacyLiveCandidates>[0]["client"],
      projectId: "p1",
      roots: [{ id: "main", path: "/repo" }],
      path: ".",
    });
    expect(plain).toMatchObject({ status: "resolved", root_id: "main", path: ".", entry_kind: "folder" });

    const withWorktree = await resolveLegacyLiveCandidates({
      client: {
        browseProjectSource,
        listGitRepos: vi.fn(async () => ({ active_repo_id: "repo-1", repos: [{ repo_id: "repo-1", available: true }] })),
        listGitWorktrees: vi.fn(async () => ({ worktrees: [{ worktree_id: "wt-1", available: true, is_project_checkout: true }] })),
      } as unknown as Parameters<typeof resolveLegacyLiveCandidates>[0]["client"],
      projectId: "p1",
      roots: [{ id: "main", path: "/repo" }],
      path: ".",
    });
    expect(withWorktree).toMatchObject({ status: "resolved", root_id: "main", repo_id: "repo-1", worktree_id: "wt-1", path: ".", entry_kind: "folder" });
  });
  it("classifies worker file buffers and excludes null and trust pseudo-IDs", () => {
    expect(isWorkerFileBuffer(null)).toBe(false);
    expect(isWorkerFileBuffer(undefined)).toBe(false);
    expect(isWorkerFileBuffer({})).toBe(false);
    expect(isWorkerFileBuffer({ jobId: "trust:abc" })).toBe(false);
    expect(isWorkerFileBuffer({ jobId: "job-1" })).toBe(true);
    expect(isWorkerFileBuffer({ workspaceKey: "ws-1" })).toBe(true);
  });

  it("builds typed WorkerFileTarget from a worker buffer and returns null without workspaceKey", () => {
    expect(
      workerFileTargetFromBuffer("p1", { rootId: "r1", path: "src/a.ts" }),
    ).toBeNull();
    expect(
      workerFileTargetFromBuffer("p1", {
        workspaceKey: "ws-1",
        incarnation: "inc-1",
        rootId: "r1",
        path: "src/config.ts",
        workerLabel: "worker-a",
        workerDisplayPrefix: "@R2/",
        jobId: "job-1",
      }, "sess-1"),
    ).toEqual({
      kind: "worker",
      projectId: "p1",
      sessionId: "sess-1",
      workspaceKey: "ws-1",
      incarnation: "inc-1",
      capturedRootId: "r1",
      path: "src/config.ts",
      label: "worker-a",
      displayPrefix: "@R2/",
      workerId: "job-1",
    });
    expect(
      workerFileTargetFromBuffer("p1", {
        workspaceKey: "ws-2",
        rootId: "r1",
        path: "src/b.ts",
      }),
    ).toEqual({
      kind: "worker",
      projectId: "p1",
      workspaceKey: "ws-2",
      capturedRootId: "r1",
      path: "src/b.ts",
      label: "Worker",
    });
  });

  it("forwards workspaceKey and expectedIncarnation when opening a live worker target", async () => {
    const dispatched: SourceNavigationRequest[] = [];
    registerOpenSourceProjectLookup(() => ({ roots }));
    const release = registerOpenSourceSink((req) => dispatched.push(req));
    try {
      const outcome = await openVerifiedFileTarget({
        kind: "live",
        projectId: "p1",
        rootId: "main",
        path: "src/config.ts",
        workerId: "job-1",
        workspaceKey: "ws-1",
        expectedIncarnation: "inc-1",
        entryKind: "file",
        line: 4,
        endLine: 9,
      });
      expect(outcome).toEqual({ status: "opened-live", result: { status: "opened-in-app" } });
      expect(dispatched).toEqual([
        expect.objectContaining({
          projectId: "p1",
          rootId: "main",
          path: "src/config.ts",
          jobId: "job-1",
          workspaceKey: "ws-1",
          expectedIncarnation: "inc-1",
          line: 4,
          endLine: 9,
          intent: "permanent",
        }),
      ]);
    } finally {
      release();
    }
  });
});
