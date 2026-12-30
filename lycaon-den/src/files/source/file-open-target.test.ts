import { isWorkerFileBuffer } from "../documents/project-files-buffer-kind.ts";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import {
  registerOpenSourceProjectLookup,
  registerOpenSourceSink,
  resetOpenSourceForTests,
  type SourceNavigationRequest,
} from "../../platform/navigation/open-source.ts";
import {
  fileOpenTarget,
  openVerifiedFileTarget,
  resolveLegacyLiveCandidates,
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
    expect(fileOpenTarget({ ...file, rootId: "missing" }, roots)?.unavailable).toBeTruthy();
    expect(fileOpenTarget({ ...file, jobId: "job-1" }, roots)).toBeNull();
    expect(fileOpenTarget({ ...file, workspaceKey: "ws-1" }, roots)).toBeNull();
  });
  it("disables absent files and omits composed documents with no disk target", () => {
    expect(fileOpenTarget({ ...file, kind: "walk" }, roots)).toBeNull();
    expect(fileOpenTarget({ ...file, sourcePresent: false }, roots)?.unavailable).toBeTruthy();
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
  it("classifies worker files and excludes composed panes that carry a job", () => {
    expect(isWorkerFileBuffer(null)).toBe(false);
    expect(isWorkerFileBuffer(undefined)).toBe(false);
    expect(isWorkerFileBuffer({ kind: "text" })).toBe(false);
    expect(isWorkerFileBuffer({ kind: "diff", jobId: "review-change" })).toBe(false);
    expect(isWorkerFileBuffer({ kind: "text", jobId: "job-1" })).toBe(true);
    expect(isWorkerFileBuffer({ kind: "text", workspaceKey: "ws-1" })).toBe(true);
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

  it("keeps unreadable checkouts distinct from missing files and asks instead of opening the sole readable match", async () => {
    const listGitRepos = vi.fn(async () => ({
      active_repo_id: "repo-1",
      repos: [{ repo_id: "repo-1", available: true }],
    }));
    const listGitWorktrees = vi.fn(async () => ({
      worktrees: [
        { worktree_id: "wt-1", available: true, is_project_checkout: true },
        { worktree_id: "wt-2", available: true, is_project_checkout: false },
      ],
    }));

    // wt-1 matches, wt-2 fails to read (non-not-found error) -> must ask (ambiguous), not auto-open wt-1.
    const unreadable = await resolveLegacyLiveCandidates({
      client: {
        listGitRepos,
        listGitWorktrees,
        browseProjectSource: vi.fn(async (_pid, _target, _sid, worktreeId) => {
          if (worktreeId === "wt-1") return { entries: [{ name: "a.ts", is_dir: false }] };
          throw new Error("checkout I/O error");
        }),
      } as unknown as Parameters<typeof resolveLegacyLiveCandidates>[0]["client"],
      projectId: "p1",
      roots: [{ id: "main", path: "/repo" }],
      path: "src/a.ts",
    });
    expect(unreadable.status).toBe("ambiguous");
    expect(unreadable.candidates).toHaveLength(1);
    expect(unreadable.candidates?.[0]).toMatchObject({ root_id: "main", worktree_id: "wt-1", path: "src/a.ts" });

    // wt-1 has no match, wt-2 fails to read -> unavailable, not missing.
    const noneReadable = await resolveLegacyLiveCandidates({
      client: {
        listGitRepos,
        listGitWorktrees,
        browseProjectSource: vi.fn(async (_pid, _target, _sid, worktreeId) => {
          if (worktreeId === "wt-1") return { entries: [] };
          throw new Error("checkout I/O error");
        }),
      } as unknown as Parameters<typeof resolveLegacyLiveCandidates>[0]["client"],
      projectId: "p1",
      roots: [{ id: "main", path: "/repo" }],
      path: "src/a.ts",
    });
    expect(noneReadable.status).toBe("unavailable");

    // Control: wt-1 matches, wt-2 confirms source_not_found -> resolves cleanly to wt-1.
    const confirmedAbsent = await resolveLegacyLiveCandidates({
      client: {
        listGitRepos,
        listGitWorktrees,
        browseProjectSource: vi.fn(async (_pid, _target, _sid, worktreeId) => {
          if (worktreeId === "wt-1") return { entries: [{ name: "a.ts", is_dir: false }] };
          throw new LycaonApiError("not found", 404, "source_not_found");
        }),
      } as unknown as Parameters<typeof resolveLegacyLiveCandidates>[0]["client"],
      projectId: "p1",
      roots: [{ id: "main", path: "/repo" }],
      path: "src/a.ts",
    });
    expect(confirmedAbsent.status).toBe("resolved");
    expect(confirmedAbsent).toMatchObject({ root_id: "main", worktree_id: "wt-1", path: "src/a.ts" });
  });
});
