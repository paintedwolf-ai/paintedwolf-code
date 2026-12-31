import { publishProjectFolders } from "../source/project-checkout-test-fixture.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { resetProjectFilesForTests } from "../documents/project-files-buffer-lifecycle.ts";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LycaonApiError, type CheckoutWriteTarget } from "../../api/http.ts";
import type { SourceComparison } from "../../api/types.ts";
import { computeDiffHunks } from "../review/line-diff.ts";
import {
  applyFilePutBatch,
  applyFileUndo,
  restoreFileVersion,
  writeFileContent,
} from "./file-mutations.ts";
import {
  historyUnavailableCopy,
  isCreateDiff,
  isTombstoneDiff,
  planFileRevert,
  rejectHunkInFile,
  revertFileToBaseline,
} from "../history/file-revert.ts";
import {
  comparisonEndpoints,
  type ComparisonEndpoints,
} from "../source/source-comparison.ts";

function comparison(
  before: string,
  after: string,
  opts: { beforeAbsent?: boolean; afterAbsent?: boolean } = {},
): SourceComparison {
  const side = (content: string, absent: boolean) => ({
    state: absent ? "absent" as const : "content" as const,
    size_bytes: content.length,
    availability: absent ? "absent" as const : "available" as const,
    content,
    ...(absent ? {} : { sha256: `sha-${content.length}` }),
  });
  return {
    truncated: false,
    in_range: true,
    before: side(before, opts.beforeAbsent === true),
    after: side(after, opts.afterAbsent === true),
    location_changed: false,
  };
}

/** Narrows a fixture to its endpoints; the fixtures always have them. */
function endpoints(diff: SourceComparison): ComparisonEndpoints {
  const pair = comparisonEndpoints(diff);
  expect(pair).not.toBeNull();
  return pair!;
}

describe("file actions", () => {
  beforeEach(() => publishProjectFolders("p1", "r1", "r"));
  afterEach(resetProjectFilesForTests);

  it.each([
    { name: "a known version", baseSha256: "sha-reviewed", live: { content: "newer\n", sha256: "sha-newer" }, written: false },
    { name: "no known version", baseSha256: undefined, live: { content: "newer\n", sha256: "sha-newer" }, written: false },
    { name: "an unchanged file", baseSha256: undefined, live: { content: "after\n", sha256: "sha-reviewed" }, written: true },
  ])("rejects a hunk only in the reviewed text ($name)", async ({ baseSha256, live, written }) => {
    const replaceProjectSource = vi.fn().mockResolvedValue({ sha256: "next" });
    const client = stubClient({
      getProjectSource: vi.fn().mockResolvedValue({ ...live, encoding: "utf-8" }),
      replaceProjectSource,
    });
    const result = await rejectHunkInFile(client, "p1", {
      rootId: "r1", path: "a.ts", before: "before\n", after: "after\n", baseSha256,
      hunk: { kind: "change", beforeStart: 0, beforeEnd: 1, afterStart: 0, afterEnd: 1 },
      checkout: { checkoutTarget: "project" },
    });
    if (written) {
      expect(result.ok).toBe(true);
      expect(replaceProjectSource).toHaveBeenCalledExactlyOnceWith(
        "p1", expect.objectContaining({ content: "before\n", base_sha256: "sha-reviewed" }), undefined, { checkoutTarget: "project" },
      );
    } else {
      expect(result).toEqual({ ok: false, conflict: true });
      expect(replaceProjectSource).not.toHaveBeenCalled();
    }
  });

  it("maps 409 to conflict without blind retry", async () => {
    const client = stubClient({
      replaceProjectSource: vi.fn().mockRejectedValue(
        new LycaonApiError("Conflict", 409, "source_mutation_diverged"),
      ),
    });
    const res = await writeFileContent(client, "p1", {
      rootId: "r1",
      path: "a.ts",
      content: "x\n",
      encoding: "utf-8",
      baseSha256: "old",
      checkout: { checkoutTarget: "project" },
    });
    expect(res).toEqual({ ok: false, conflict: true });
  });

  it("forwards the required checkout target to replaceProjectSource without root lookup", async () => {
    resetProjectFilesForTests();
    const replaceProjectSource = vi.fn().mockResolvedValue({ sha256: "next-sha", size_bytes: 4 });
    const client = stubClient({ replaceProjectSource });
    const res = await writeFileContent(client, "p-unregistered", {
      rootId: "r-unregistered",
      path: "a.ts",
      content: "next",
      encoding: "utf-8",
      baseSha256: "old",
      checkout: { worktreeId: "wt-explicit" },
    }, "sess-1");
    expect(res).toEqual({ ok: true, sha256: "next-sha" });
    expect(replaceProjectSource).toHaveBeenCalledWith(
      "p-unregistered",
      expect.objectContaining({ path: "a.ts", root_id: "r-unregistered", content: "next", base_sha256: "old" }),
      "sess-1",
      { worktreeId: "wt-explicit" },
    );
  });

  it("maps a 404 restoring a version to conflict, same as a 409", async () => {
    const restoreProjectSourceVersion = vi.fn().mockRejectedValue(
      new LycaonApiError("Not Found", 404, "source_not_found"),
    );
    const client = stubClient({ restoreProjectSourceVersion });
    const res = await restoreFileVersion(client, "p1", {
      checkout: { checkoutTarget: "project" },
      versionId: "version-1",
      fileId: "file-a",
      rootId: "r1",
      path: "a.ts",
      base: { state: "content", sha256: "after-sha" },
    });
    expect(res).toEqual({ ok: false, conflict: true });
  });

  it("reports batch skips for conflicts", async () => {
    const put = vi
      .fn()
      .mockResolvedValueOnce({ sha256: "ok", size_bytes: 1 })
      .mockRejectedValueOnce(new LycaonApiError("Conflict", 409, "source_mutation_diverged"));
    const client = stubClient({ replaceProjectSource: put });
    const report = await applyFilePutBatch(client, "p1", [
      {
        rootId: "r",
        path: "a.ts",
        content: "a\n",
        encoding: "utf-8",
        baseSha256: "1",
        undoContent: "A\n",
        checkout: { checkoutTarget: "project" },
      },
      {
        rootId: "r",
        path: "b.ts",
        content: "b\n",
        encoding: "utf-8",
        baseSha256: "2",
        undoContent: "B\n",
        checkout: { checkoutTarget: "project" },
      },
    ]);
    expect(report.ok).toBe(1);
    expect(report.skipped).toEqual([{ path: "b.ts", reason: "changed since" }]);
    expect(report.undos).toEqual([
      {
        kind: "put",
        rootId: "r",
        path: "a.ts",
        content: "A\n",
        encoding: "utf-8",
        baseSha256: "ok",
        checkout: { checkoutTarget: "project" },
      },
    ]);
  });

  it("exposes the history-unavailable copy", () => {
    expect(historyUnavailableCopy()).toBe(
      "This comparison has metadata, but its text content is unavailable.",
    );
    expect(historyUnavailableCopy({
      ...comparison("old\n", "new\n"),
      after: {
        state: "content",
        size_bytes: 4,
        availability: "unavailable",
        content: "",
      },
    })).toContain("unavailable");
  });

  it("classifies tombstone and create diffs", () => {
    expect(
      isTombstoneDiff(
        endpoints(comparison("old\n", "", { afterAbsent: true })),
        { state: "absent" },
      ),
    ).toBe(true);
    expect(
      isCreateDiff(endpoints(comparison("", "new\n", { beforeAbsent: true }))),
    ).toBe(true);
  });

  it("plans a deleted-file revert as create", async () => {
    const client = stubClient({
      getProjectSourceComparison: vi.fn().mockResolvedValue(
        comparison("kept\n", "", { afterAbsent: true }),
      ),
    });
    const plan = await planFileRevert(client, "p1", {
      checkout: { checkoutTarget: "project" },
      fileId: "file-gone",
      rootId: "r1",
      path: "gone.ts",
      baseline: "presentation",
      tip: { state: "absent" },
    });
    expect(plan).toMatchObject({
      ok: true,
      member: { kind: "create", path: "gone.ts", content: "kept\n" },
    });
  });

  it("plans a created-file revert as guarded delete with expected sha256", async () => {
    const client = stubClient({
      getProjectSourceComparison: vi.fn().mockResolvedValue(
        comparison("", "new\n", { beforeAbsent: true }),
      ),
    });
    const plan = await planFileRevert(client, "p1", {
      checkout: { checkoutTarget: "project" },
      fileId: "file-new",
      rootId: "r1",
      path: "new.ts",
      baseline: "presentation",
    });
    expect(plan).toMatchObject({
      ok: true,
      member: { kind: "delete", path: "new.ts", baseSha256: "sha-4" },
    });
  });

  it("reverts a deleted file with atomic create-with-content and no follow-up get or put", async () => {
    const client = stubClient({
      getProjectSourceComparison: vi.fn().mockResolvedValue(
        comparison("kept\n", "", { afterAbsent: true }),
      ),
      createProjectSourceEntry: vi.fn().mockResolvedValue({
        path: "gone.ts",
        sha256: "full",
        size_bytes: 5,
      }),
      getProjectSource: vi.fn(),
      replaceProjectSource: vi.fn(),
    });
    const res = await revertFileToBaseline(client, "p1", {
      checkout: { checkoutTarget: "project" },
      fileId: "file-gone",
      rootId: "r1",
      path: "gone.ts",
      baseline: "presentation",
      tip: { state: "absent" },
    });
    expect(res).toMatchObject({
      ok: true,
      label: "Reverted gone.ts",
      undo: { kind: "delete", path: "gone.ts", baseSha256: "full" },
    });
    expect(client.createProjectSourceEntry).toHaveBeenCalledWith(
      "p1",
      expect.objectContaining({
        path: "gone.ts",
        kind: "file",
        root_id: "r1",
        content: "kept\n",
        encoding: "utf-8",
      }),
      undefined,
      { checkoutTarget: "project" },
    );
    expect(client.getProjectSource).not.toHaveBeenCalled();
    expect(client.replaceProjectSource).not.toHaveBeenCalled();
  });

  it("does not delete an occupied path when atomic create conflicts", async () => {
    const client = stubClient({
      getProjectSourceComparison: vi.fn().mockResolvedValue(
        comparison("kept\n", "", { afterAbsent: true }),
      ),
      createProjectSourceEntry: vi.fn().mockRejectedValue(
        new LycaonApiError("Conflict", 409, "source_already_exists"),
      ),
      deleteProjectSource: vi.fn().mockResolvedValue(undefined),
    });
    const res = await revertFileToBaseline(client, "p1", {
      checkout: { checkoutTarget: "project" },
      fileId: "file-gone",
      rootId: "r1",
      path: "gone.ts",
      baseline: "presentation",
      tip: { state: "absent" },
    });
    expect(res).toEqual({ ok: false, conflict: true });
    expect(client.deleteProjectSource).not.toHaveBeenCalled();
  });

  it("fails closed when createProjectSourceEntry omits sha256 for non-empty restored content", async () => {
    const client = stubClient({
      getProjectSourceComparison: vi.fn().mockResolvedValue(
        comparison("kept\n", "", { afterAbsent: true }),
      ),
      createProjectSourceEntry: vi.fn().mockResolvedValue({ path: "gone.ts" }),
      deleteProjectSource: vi.fn().mockResolvedValue(undefined),
    });
    const res = await revertFileToBaseline(client, "p1", {
      checkout: { checkoutTarget: "project" },
      fileId: "file-gone",
      rootId: "r1",
      path: "gone.ts",
      baseline: "presentation",
      tip: { state: "absent" },
    });
    expect(res).toEqual({
      ok: false,
      conflict: false,
      error: "Host did not confirm the created file content digest.",
    });
    expect("undo" in res).toBe(false);
    expect(client.deleteProjectSource).not.toHaveBeenCalled();
  });

  it("preserves intervening content B when reverting an untracked creation reviewed at tip A", async () => {
    const disk = new Map<string, { content: string; sha256: string }>([
      ["untracked.ts", { content: "content-B\n", sha256: "sha-B" }],
    ]);
    const deleteProjectSource = vi.fn(async (_pid, path, opts) => {
      const live = disk.get(path);
      if (!live || live.sha256 !== opts.baseSha256) {
        throw new LycaonApiError("Conflict", 409, "source_write_conflict");
      }
      disk.delete(path);
    });
    const client = stubClient({
      getProjectSourceComparison: vi.fn().mockResolvedValue({
        ...comparison("", "content-A\n", { beforeAbsent: true }),
        after: {
          state: "content",
          size_bytes: 10,
          availability: "available",
          content: "content-A\n",
          sha256: "sha-A",
        },
      }),
      deleteProjectSource,
    });

    const res = await revertFileToBaseline(client, "p1", {
      checkout: { checkoutTarget: "project" },
      fileId: "file-untracked",
      rootId: "r1",
      path: "untracked.ts",
      baseline: "presentation",
      tip: { state: "content", sha256: "sha-A" },
    });

    expect(res).toEqual({ ok: false, conflict: true });
    expect("undo" in res).toBe(false);
    expect(deleteProjectSource).toHaveBeenCalledWith(
      "p1",
      "untracked.ts",
      expect.objectContaining({ baseSha256: "sha-A" }),
    );
    expect(disk.get("untracked.ts")).toEqual({ content: "content-B\n", sha256: "sha-B" });
  });

  it("rejects stale comparison vs reviewed tip at click before calling deleteProjectSource", async () => {
    const deleteProjectSource = vi.fn();
    const client = stubClient({
      getProjectSourceComparison: vi.fn().mockResolvedValue({
        ...comparison("", "content-A\n", { beforeAbsent: true }),
        after: {
          state: "content",
          size_bytes: 10,
          availability: "available",
          content: "content-A\n",
          sha256: "sha-A",
        },
      }),
      deleteProjectSource,
    });

    const res = await revertFileToBaseline(client, "p1", {
      checkout: { checkoutTarget: "project" },
      fileId: "file-untracked",
      rootId: "r1",
      path: "untracked.ts",
      baseline: "presentation",
      tip: { state: "content", sha256: "sha-B" },
    });

    expect(res).toEqual({ ok: false, conflict: true });
    expect("undo" in res).toBe(false);
    expect(deleteProjectSource).not.toHaveBeenCalled();
  });

  it("refuses unguarded delete when expected baseSha256 is missing and never rebases onto arbitrary bytes", async () => {
    const deleteProjectSource = vi.fn();
    const client = stubClient({
      getProjectSource: vi.fn().mockResolvedValue({
        content: "different-bytes\n",
        sha256: "sha-different",
        encoding: "utf-8",
      }),
      deleteProjectSource,
    });

    const missingBase = await applyFileUndo(client, "p1", {
      kind: "delete",
      rootId: "r1",
      path: "a.ts",
      baseSha256: "",
      checkout: { checkoutTarget: "project" },
    });
    expect(missingBase.ok).toBe(false);
    expect(deleteProjectSource).not.toHaveBeenCalled();

    const diverged = await applyFileUndo(client, "p1", {
      kind: "delete",
      rootId: "r1",
      path: "a.ts",
      baseSha256: "sha-original",
      checkout: { checkoutTarget: "project" },
    });
    expect(diverged).toEqual({ ok: false, conflict: true });
    expect(deleteProjectSource).not.toHaveBeenCalled();
  });

  it("rejects a hunk with a put and holds the previous after for undo", async () => {
    const before = "a\nb\n";
    const after = "a\nB\n";
    const hunk = computeDiffHunks(before, after).find((h) => h.kind === "change")!;
    const client = stubClient({
      replaceProjectSource: vi.fn().mockResolvedValue({ sha256: "next", size_bytes: 4 }),
    });
    const res = await rejectHunkInFile(client, "p1", {
      checkout: { checkoutTarget: "project" },
      rootId: "r1",
      path: "a.ts",
      hunk,
      before,
      after,
      encoding: "utf-8",
      baseSha256: "old",
    });
    expect(res).toMatchObject({
      ok: true,
      label: "Rejected hunk in a.ts",
      undo: { kind: "put", content: after, baseSha256: "next" },
    });
  });

  it("undoes a deleted-file revert and remembers its bytes", async () => {
    const client = stubClient({
      getProjectSource: vi.fn().mockResolvedValue({
        sha256: "full",
        encoding: "utf-8",
        content: "kept\n",
      }),
      deleteProjectSource: vi.fn().mockResolvedValue(undefined),
    });
    const res = await applyFileUndo(client, "p1", {
      kind: "delete",
      rootId: "r1",
      path: "gone.ts",
      baseSha256: "full",
      checkout: { checkoutTarget: "project" },
    });
    expect(res).toMatchObject({
      ok: true,
      undo: { kind: "create", path: "gone.ts", content: "kept\n" },
    });
    expect(client.deleteProjectSource).toHaveBeenCalled();
  });

  it("does not delete when it cannot capture Undo bytes", async () => {
    const client = stubClient({
      getProjectSource: vi.fn().mockRejectedValue(new Error("read failed")),
      deleteProjectSource: vi.fn(),
    });
    const res = await applyFileUndo(client, "p1", {
      kind: "delete",
      rootId: "r1",
      path: "gone.ts",
      baseSha256: "full",
      checkout: { checkoutTarget: "project" },
    });
    expect(res).toEqual({ ok: false, conflict: false, error: "read failed" });
    expect(client.deleteProjectSource).not.toHaveBeenCalled();
  });

  it("does not delete when live file encoding is missing", async () => {
    const client = stubClient({
      getProjectSource: vi.fn().mockResolvedValue({
        sha256: "full",
        content: "kept\n",
      }),
      deleteProjectSource: vi.fn(),
    });
    const res = await applyFileUndo(client, "p1", {
      kind: "delete",
      rootId: "r1",
      path: "gone.ts",
      baseSha256: "full",
      checkout: { checkoutTarget: "project" },
    });
    expect(res).toEqual({ ok: false, conflict: false, error: "Could not determine the file encoding." });
    expect(client.deleteProjectSource).not.toHaveBeenCalled();
  });

  it("fails closed when rejecting a hunk on an absent tip without encoding", async () => {
    const before = "a\nb\n";
    const after = "a\nB\n";
    const hunk = computeDiffHunks(before, after).find((h) => h.kind === "change")!;
    const client = stubClient({
      createProjectSourceEntry: vi.fn(),
    });
    const res = await rejectHunkInFile(client, "p1", {
      checkout: { checkoutTarget: "project" },
      rootId: "r1",
      path: "a.ts",
      hunk,
      before,
      after,
      tip: { state: "absent" },
    });
    expect(res).toEqual({ ok: false, conflict: false, error: "File is no longer editable." });
    expect(client.createProjectSourceEntry).not.toHaveBeenCalled();
  });

  it("applies exact-version Undo through the version restore endpoint", async () => {
    const restoreProjectSourceVersion = vi.fn().mockResolvedValue({
      version_id: "version-before",
      previous_version_id: "version-after",
      file_id: "file-a",
      root_id: "r1",
      path: "a.ts",
      state: "content",
      sha256: "before-sha",
      changed: true,
    });
    const client = stubClient({ restoreProjectSourceVersion });
    const res = await applyFileUndo(client, "p1", {
      kind: "version",
      checkout: { checkoutTarget: "project" },
      versionId: "version-before",
      fileId: "file-a",
      rootId: "r1",
      path: "a.ts",
      base: { state: "content", sha256: "after-sha" },
    }, "session-1");
    expect(restoreProjectSourceVersion).toHaveBeenCalledWith(
      "p1",
      "version-before",
      expect.objectContaining({
        file_id: "file-a",
        base: { state: "content", sha256: "after-sha" },
      }),
      "session-1",
      { checkoutTarget: "project" },
    );
    expect(res).toMatchObject({
      ok: true,
      undo: {
        kind: "version",
        checkout: { checkoutTarget: "project" },
        versionId: "version-after",
        base: { state: "content", sha256: "before-sha" },
      },
    });
  });

  it("uses the same second-checkout worktreeId across revert, hunk reject, create, delete, and undo when two checkouts hold the same path", async () => {
    const checkouts: Record<string, { content: string; sha256: string } | null> = {
      default: { content: "main-line-1\n", sha256: "sha-main" },
      "wt-2": { content: "wt2-after\n", sha256: "sha-wt2-after" },
    };
    const keyOf = (worktreeId?: string | readonly string[]) =>
      typeof worktreeId === "string" ? worktreeId : "default";

    const getProjectSource = vi.fn(
      async (
        _projectId: string,
        _path: string,
        opts?: { rootId?: string; sessionId?: string; worktreeId?: string | readonly string[] },
      ) => {
        const entry = checkouts[keyOf(opts?.worktreeId)];
        if (!entry) throw new Error("not found");
        return { ...entry, encoding: "utf-8" as const };
      },
    );
    const replaceProjectSource = vi.fn(
      async (
        _projectId: string,
        req: { content: string; base_sha256: string },
        _sessionId: string | undefined,
        target: CheckoutWriteTarget,
      ) => {
        const k = keyOf(target.worktreeId);
        const current = checkouts[k];
        if (!current || current.sha256 !== req.base_sha256) {
          throw new Error(`sha mismatch on ${k}: got ${req.base_sha256}, want ${current?.sha256}`);
        }
        const nextSha = `sha-${k}-${req.content.trim()}`;
        checkouts[k] = { content: req.content, sha256: nextSha };
        return { sha256: nextSha };
      },
    );
    const createProjectSourceEntry = vi.fn(
      async (
        _projectId: string,
        req: { content?: string },
        _sessionId: string | undefined,
        target: CheckoutWriteTarget,
      ) => {
        const k = keyOf(target.worktreeId);
        const content = req.content ?? "";
        const sha256 = `sha-${k}-created`;
        checkouts[k] = { content, sha256 };
        return { sha256 };
      },
    );
    const deleteProjectSource = vi.fn(
      async (
        _projectId: string,
        _path: string,
        opts: { worktreeId?: string | readonly string[] },
      ) => {
        const k = keyOf(opts.worktreeId);
        const current = checkouts[k];
        if (!current) {
          throw new Error(`delete missing entry on ${k}`);
        }
        checkouts[k] = null;
      },
    );
    const client = stubClient({
      getProjectSourceComparison: vi.fn().mockResolvedValue({
        ...comparison("wt2-before\n", "wt2-after\n"),
        after: {
          state: "content",
          size_bytes: 10,
          availability: "available",
          content: "wt2-after\n",
          sha256: "sha-wt2-after",
        },
      }),
      getProjectSource,
      replaceProjectSource,
      createProjectSourceEntry,
      deleteProjectSource,
    });

    // 1. Revert file in wt-2, then undo — wt-main must stay untouched.
    const reverted = await revertFileToBaseline(client, "p1", {
      fileId: "file-a",
      rootId: "r1",
      path: "app.ts",
      baseline: "presentation",
      checkout: { worktreeId: "wt-2" },
    });
    expect(reverted.ok).toBe(true);
    expect(checkouts.default).toEqual({ content: "main-line-1\n", sha256: "sha-main" });
    expect(checkouts["wt-2"]?.content).toBe("wt2-before\n");
    if (!reverted.ok || !reverted.undo) throw new Error("expected revert undo");
    expect(reverted.undo).toMatchObject({ kind: "put", checkout: { worktreeId: "wt-2" } });

    const undoneRevert = await applyFileUndo(client, "p1", reverted.undo);
    expect(undoneRevert.ok).toBe(true);
    expect(checkouts.default).toEqual({ content: "main-line-1\n", sha256: "sha-main" });
    expect(checkouts["wt-2"]?.content).toBe("wt2-after\n");

    // 2. Reject hunk in wt-2 without preloaded sha256/encoding (forces getProjectSource read).
    const rejected = await rejectHunkInFile(client, "p1", {
      rootId: "r1",
      path: "app.ts",
      hunk: { kind: "change", beforeStart: 0, beforeEnd: 1, afterStart: 0, afterEnd: 1 },
      before: "wt2-before\n",
      after: "wt2-after\n",
      checkout: { worktreeId: "wt-2" },
    });
    expect(rejected.ok).toBe(true);
    expect(checkouts.default).toEqual({ content: "main-line-1\n", sha256: "sha-main" });
    expect(checkouts["wt-2"]?.content).toBe("wt2-before\n");
    if (!rejected.ok || rejected.undo?.kind !== "put") throw new Error("expected reject undo");
    expect(rejected.undo).toMatchObject({ kind: "put", checkout: { worktreeId: "wt-2" } });

    // 3. Delete in wt-2 without undoCreate (forces getProjectSource to prepare undo), then undo recreate.
    const deleted = await applyFileUndo(client, "p1", {
      kind: "delete",
      rootId: "r1",
      path: "app.ts",
      baseSha256: rejected.undo.baseSha256,
      checkout: { worktreeId: "wt-2" },
    });
    expect(deleted.ok).toBe(true);
    expect(checkouts.default).toEqual({ content: "main-line-1\n", sha256: "sha-main" });
    expect(checkouts["wt-2"]).toBeNull();
    if (!deleted.ok || !deleted.undo) throw new Error("expected delete undo");
    expect(deleted.undo).toMatchObject({ kind: "create", checkout: { worktreeId: "wt-2" }, content: "wt2-before\n" });

    const recreated = await applyFileUndo(client, "p1", deleted.undo);
    expect(recreated.ok).toBe(true);
    expect(checkouts.default).toEqual({ content: "main-line-1\n", sha256: "sha-main" });
    expect(checkouts["wt-2"]?.content).toBe("wt2-before\n");
    if (!recreated.ok || !recreated.undo) throw new Error("expected recreate undo");
    expect(recreated.undo).toMatchObject({ kind: "delete", checkout: { worktreeId: "wt-2" } });
  });

});
