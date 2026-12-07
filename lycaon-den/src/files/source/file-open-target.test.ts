import { afterEach, describe, expect, it, vi } from "vitest";
import { registerOpenSourceProjectLookup, registerOpenSourceSink, resetOpenSourceForTests } from "../../platform/navigation/open-source.ts";
import { fileOpenTarget, openVerifiedFileTarget, resolveLegacyLiveCandidates } from "./file-open-target.ts";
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
  it("forwards workspaceKey and expectedIncarnation when opening a live worker target", async () => {
    const sink = vi.fn();
    registerOpenSourceProjectLookup(() => ({ roots }));
    registerOpenSourceSink(sink);
    const result = await openVerifiedFileTarget({
      kind: "live",
      projectId: "p1",
      rootId: "main",
      path: "src/a.ts",
      workerId: "job-1",
      workspaceKey: "ws-key-1",
      expectedIncarnation: "inc-1",
      entryKind: "file",
    });
    expect(result).toEqual({ status: "opened-live", result: { status: "opened-in-app" } });
    expect(sink).toHaveBeenCalledWith(expect.objectContaining({
      projectId: "p1",
      rootId: "main",
      path: "src/a.ts",
      jobId: "job-1",
      workspaceKey: "ws-key-1",
      expectedIncarnation: "inc-1",
    }));
  });
});
