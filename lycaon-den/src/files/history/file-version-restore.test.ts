// @vitest-environment jsdom
import type { CheckoutWriteTarget } from "../../api/http.ts";
import type { SourceFileVersion } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";

import { beforeEach, describe, expect, it, vi } from "vitest";
import type { FileVersionView } from "./file-version.ts";
import {
  listedRestoreDisabledReason,
  restoreListedCommit,
  restoreRetainedVersion,
  versionRestoreDisabledReason,
  versionRestoreOffered,
} from "./file-version-restore.ts";
import { clearOutsideRoot, recordOutsideRoot } from "../source/outside-namespace.ts";
import { publishLinkedFolder } from "../source/project-checkout-test-fixture.ts";
import { applyFileUndo } from "../commands/file-mutations.ts";
import {
  loadedBuffer,
  resetProjectFilesViewTest,
} from "../components/project-files-view-test-harness.ts";

function selected(overrides: Partial<FileVersionView> = {}): FileVersionView {
  return { versionId: "version-old",
fileId: "file-main",
rootId: "r1",
path: "src/main.ts",
op: "write",
ts: "2026-08-23T10:00:00Z",
beforeAvailability: "available",
sha256: "older-sha",
sizeBytes: 6,
availability: "available",
...overrides, source: { kind: "text", before: "oldest\n", after: "older\n" } };
}

describe("file version restore", () => {
  beforeEach(resetProjectFilesViewTest);

  it("offers restore on a file's own past version, never on a comparison preview tab", () => {
    const version = selected();
    expect(versionRestoreOffered({ kind: "text" }, version)).toBe(true);
    expect(versionRestoreOffered({ kind: "text" }, null)).toBe(false);
    expect(versionRestoreOffered({ kind: "diff", diffPreview: { version, title: "Preview" } }, version)).toBe(false);
  });

  it("disables restore for drafts, unavailable bytes, and the current state", () => {
    const buffer = { ...loadedBuffer(), fileId: "file-main" };
    const history = {
      status: "ready" as const,
      gitStatus: "ready" as const,
      current: { state: "content" as const, sha256: buffer.baseSha256 ?? undefined },
      versions: [],
      commits: [],
      arrivals: [],
      gitHistoryState: "available" as const,
      trackedSince: null,
      nextVersionsCursor: null,
      nextGitCursor: null,
      loadingMore: false,
    };
    expect(versionRestoreDisabledReason({
      projectId: "project-1", buffer: { ...buffer, dirty: true }, history, version: selected(),
      restoring: false,
    })).toContain("Save or discard");
    expect(versionRestoreDisabledReason({
      projectId: "project-1", buffer, history, version: selected({ availability: "unavailable" }),
      restoring: false,
    })).toContain("unavailable");
    expect(versionRestoreDisabledReason({
      projectId: "project-1", buffer, history, version: selected({ availability: "binary" }),
      restoring: false,
    })).toBeNull();
    expect(versionRestoreDisabledReason({
      projectId: "project-1", buffer, history, version: selected({ sha256: buffer.baseSha256 }),
      restoring: false,
    })).toContain("already matches");
  });

  it("restores through the version endpoint and returns exact version Undo", async () => {
    const buffer = { ...loadedBuffer(), branchId: "", fileId: "file-main" };
    const restoreProjectSourceVersion = vi.fn().mockResolvedValue({
      version_id: "version-old",
      previous_version_id: "version-current",
      file_id: buffer.fileId,
      root_id: buffer.rootId,
      path: buffer.path,
      state: "content",
      sha256: "older-sha",
      changed: true,
    });
    const result = await restoreRetainedVersion({
      client: stubClient({ restoreProjectSourceVersion }),
      projectId: "project-1",
      sessionId: "session-1",
      buffer,
      history: {
        status: "ready",
        gitStatus: "ready",
        current: { state: "content", sha256: buffer.baseSha256 ?? undefined },
        versions: [],
        commits: [],
        arrivals: [],
        gitHistoryState: "available" as const,
        trackedSince: null,
        nextVersionsCursor: null,
        nextGitCursor: null,
        loadingMore: false,
      },
      versionId: "version-old",
    });

    expect(restoreProjectSourceVersion).toHaveBeenCalledWith(
      "project-1",
      "version-old",
      expect.objectContaining({
        file_id: buffer.fileId,
        root_id: buffer.rootId,
        path: buffer.path,
        base: { state: "content", sha256: buffer.baseSha256 },
      }),
      "session-1",
      { checkoutTarget: "project" },
    );
    expect(result).toMatchObject({
      ok: true,
      undo: {
        kind: "version",
        versionId: "version-current",
        base: { state: "content", sha256: "older-sha" },
      },
    });
  });

  it("restores retained content over a deleted current file", async () => {
    const buffer = {
      ...loadedBuffer(),
      branchId: "",
      fileId: "file-main",
      baseSha256: null,
      loadError: "Source file not found",
    };
    const restoreProjectSourceVersion = vi.fn().mockResolvedValue({
      version_id: "version-old",
      file_id: buffer.fileId,
      root_id: buffer.rootId,
      path: buffer.path,
      state: "content",
      sha256: "older-sha",
      changed: true,
    });
    const result = await restoreRetainedVersion({
      client: stubClient({ restoreProjectSourceVersion }),
      projectId: "project-1",
      buffer,
      history: {
        status: "ready",
        gitStatus: "ready",
        current: { state: "absent" },
        versions: [],
        commits: [],
        arrivals: [],
        gitHistoryState: "available" as const,
        trackedSince: null,
        nextVersionsCursor: null,
        nextGitCursor: null,
        loadingMore: false,
      },
      versionId: "version-old",
    });

    expect(restoreProjectSourceVersion).toHaveBeenCalledWith(
      "project-1",
      "version-old",
      expect.objectContaining({ base: { state: "absent" } }),
      undefined,
      { checkoutTarget: "project" },
    );
    expect(result).toMatchObject({
      ok: true,
      undo: { kind: "delete", rootId: buffer.rootId, path: buffer.path },
    });
  });

  it("restores the state a deletion removed before history loads", async () => {
    const buffer = {
      ...loadedBuffer(),
      branchId: "",
      fileId: "file-main",
      baseSha256: null,
      deleted: {
        deleted_at: "2026-09-24T10:00:00Z",
        previous: { version_id: "version-old", state: "content" as const, size_bytes: 12, availability: "available" as const },
      },
    };
    const restoreProjectSourceVersion = vi.fn().mockResolvedValue({
      version_id: "version-restored", file_id: buffer.fileId, root_id: buffer.rootId, path: buffer.path,
      state: "content", sha256: "older-sha", changed: true,
    });
    const result = await restoreRetainedVersion({
      client: stubClient({ restoreProjectSourceVersion }),
      projectId: "project-1",
      buffer,
      history: {
        status: "idle", gitStatus: "idle", current: null, versions: [], commits: [], arrivals: [],
        gitHistoryState: "not_requested" as const, trackedSince: null, nextVersionsCursor: null, nextGitCursor: null, loadingMore: false,
      },
      versionId: "version-old",
    });

    expect(restoreProjectSourceVersion).toHaveBeenCalledWith(
      "project-1",
      "version-old",
      expect.objectContaining({ base: { state: "absent" } }),
      undefined,
      { checkoutTarget: "project" },
    );
    expect(result).toMatchObject({ ok: true, undo: { kind: "delete", rootId: buffer.rootId, path: buffer.path } });
  });

  it("omits fallback undo when buffer encoding is unavailable and uses declared encoding when present", async () => {
    const baseHistory = {
      status: "ready" as const,
      gitStatus: "ready" as const,
      current: { state: "content" as const, sha256: loadedBuffer().baseSha256 ?? undefined },
      versions: [],
      commits: [],
      arrivals: [],
      gitHistoryState: "available" as const,
      trackedSince: null,
      nextVersionsCursor: null,
      nextGitCursor: null,
      loadingMore: false,
    };

    const noEncodingBuffer = { ...loadedBuffer(), branchId: "", fileId: "file-main", encoding: null };
    const restoreNoEncoding = vi.fn().mockResolvedValue({
      version_id: "version-old",
      file_id: noEncodingBuffer.fileId,
      root_id: noEncodingBuffer.rootId,
      path: noEncodingBuffer.path,
      state: "content",
      sha256: "older-sha",
      changed: true,
    });
    const noEncodingResult = await restoreRetainedVersion({
      client: stubClient({ restoreProjectSourceVersion: restoreNoEncoding }),
      projectId: "project-1",
      buffer: noEncodingBuffer,
      history: baseHistory,
      versionId: "version-old",
    });
    expect(noEncodingResult).toMatchObject({ ok: true, undo: undefined });

    const utf8Buffer = { ...loadedBuffer(), branchId: "", fileId: "file-main", encoding: "utf-8" as const };
    const putResult = await restoreRetainedVersion({
      client: stubClient({ restoreProjectSourceVersion: restoreNoEncoding }),
      projectId: "project-1",
      buffer: utf8Buffer,
      history: baseHistory,
      versionId: "version-old",
    });
    expect(putResult).toMatchObject({
      ok: true,
      undo: { kind: "put", encoding: "utf-8", baseSha256: "older-sha" },
    });

    if (!putResult.ok || !putResult.undo) throw new Error("expected a put undo");
    publishLinkedFolder("project-1", utf8Buffer.rootId, "wt-b");
    const replaceProjectSource = vi.fn().mockResolvedValue({ sha256: utf8Buffer.baseSha256 });
    const undone = await applyFileUndo(stubClient({ replaceProjectSource }), "project-1", putResult.undo);
    expect(undone.ok).toBe(true);
    expect(replaceProjectSource).toHaveBeenCalledExactlyOnceWith(
      "project-1", expect.objectContaining({ base_sha256: "older-sha" }), undefined, { checkoutTarget: "project" },
    );

    const restoreAbsent = vi.fn().mockResolvedValue({
      version_id: "version-old",
      file_id: utf8Buffer.fileId,
      root_id: utf8Buffer.rootId,
      path: utf8Buffer.path,
      state: "absent",
      changed: true,
    });
    const createResult = await restoreRetainedVersion({
      client: stubClient({ restoreProjectSourceVersion: restoreAbsent }),
      projectId: "project-1",
      buffer: utf8Buffer,
      history: baseHistory,
      versionId: "version-old",
    });
    expect(createResult).toMatchObject({
      ok: true,
      undo: { kind: "create", encoding: "utf-8" },
    });

    const restoreProjectSourceCommitState = vi.fn().mockResolvedValue({
      commit: "abcdef1234567",
      file_id: noEncodingBuffer.fileId,
      root_id: noEncodingBuffer.rootId,
      path: noEncodingBuffer.path,
      state: "content",
      sha256: "commit-sha",
      changed: true,
    });
    const commitResult = await restoreListedCommit({
      client: stubClient({ restoreProjectSourceCommitState }),
      projectId: "project-1",
      buffer: noEncodingBuffer,
      history: baseHistory,
      entry: {
        commit: {
          commit: "abcdef1234567",
          subject: "Old commit",
          author_name: "Author",
          authored_at: "2026-08-23T10:00:00Z",
          committed_at: "2026-08-23T10:00:00Z",
          source_path: noEncodingBuffer.path,
          blob_oid: "blob-123",
        },
        previousBlobOid: null,
      },
    });
    expect(commitResult).toMatchObject({ ok: true, undo: undefined });
  });

  it("scopes fallback put, create, and delete undos to the buffer checkout when two checkouts share a path", async () => {
    const baseHistory = {
      status: "ready" as const,
      gitStatus: "ready" as const,
      current: { state: "content" as const, sha256: "sha-wt-before" },
      versions: [],
      commits: [],
      arrivals: [],
      gitHistoryState: "available" as const,
      trackedSince: null,
      nextVersionsCursor: null,
      nextGitCursor: null,
      loadingMore: false,
    };

    const files = new Map<string, { content: string; sha256: string } | null>([
      ["main", { content: "main-bytes\n", sha256: "sha-restored" }],
      ["wt-b", { content: "restored-bytes\n", sha256: "sha-restored" }],
    ]);

    const client = stubClient({
      restoreProjectSourceVersion: vi.fn(),
      getProjectSource: vi.fn(async (_projectId, _path, opts) => {
        const key = typeof opts?.worktreeId === "string" ? opts.worktreeId : "main";
        const entry = files.get(key);
        if (!entry) throw new Error(`missing in ${key}`);
        return { content: entry.content, sha256: entry.sha256, encoding: "utf-8" as const };
      }),
      replaceProjectSource: vi.fn(async (_projectId, body, _sessionId, target: CheckoutWriteTarget) => {
        const key = typeof target.worktreeId === "string" ? target.worktreeId : "main";
        files.set(key, { content: body.content, sha256: `sha-put-${key}` });
        return { sha256: `sha-put-${key}`, size_bytes: body.content.length };
      }),
      createProjectSourceEntry: vi.fn(async (_projectId, body, _sessionId, target: CheckoutWriteTarget) => {
        const key = typeof target.worktreeId === "string" ? target.worktreeId : "main";
        files.set(key, { content: body.content ?? "", sha256: `sha-created-${key}` });
        return { path: body.path, kind: "file" as const, sha256: `sha-created-${key}` };
      }),
      deleteProjectSource: vi.fn(async (_projectId, _path, opts) => {
        const key = typeof opts?.worktreeId === "string" ? opts.worktreeId : "main";
        files.set(key, null);
        return undefined;
      }),
    });

    // 1. put fallback undo
    const wtPutBuffer = {
      ...loadedBuffer({ content: "wt-original\n", sha256: "sha-wt-before" }),
      fileId: "file-wt-b",
      branchId: "worktree:wt-b",
      worktreeId: "wt-b",
      encoding: "utf-8" as const,
    };
    vi.mocked(client.restoreProjectSourceVersion).mockResolvedValueOnce({
      version_id: "v-old",
      file_id: wtPutBuffer.fileId,
      root_id: wtPutBuffer.rootId,
      path: wtPutBuffer.path,
      state: "content",
      sha256: "sha-restored",
      changed: true,
    });
    const putRestore = await restoreRetainedVersion({
      client,
      projectId: "project-1",
      buffer: wtPutBuffer,
      history: baseHistory,
      versionId: "v-old",
    });
    expect(putRestore.ok).toBe(true);
    if (!putRestore.ok || !putRestore.undo) throw new Error("expected put undo");
    expect(putRestore.undo).toMatchObject({ kind: "put", checkout: { worktreeId: "wt-b" } });
    const putUndone = await applyFileUndo(client, "project-1", putRestore.undo);
    expect(putUndone.ok).toBe(true);
    expect(files.get("wt-b")?.content).toBe("wt-original\n");
    expect(files.get("main")?.content).toBe("main-bytes\n");

    // 2. create fallback undo (restored state is absent)
    files.set("wt-b", null);
    vi.mocked(client.restoreProjectSourceVersion).mockResolvedValueOnce({
      version_id: "v-absent",
      file_id: wtPutBuffer.fileId,
      root_id: wtPutBuffer.rootId,
      path: wtPutBuffer.path,
      state: "absent",
      changed: true,
    });
    const createRestore = await restoreRetainedVersion({
      client,
      projectId: "project-1",
      buffer: wtPutBuffer,
      history: baseHistory,
      versionId: "v-absent",
    });
    expect(createRestore.ok).toBe(true);
    if (!createRestore.ok || !createRestore.undo) throw new Error("expected create undo");
    expect(createRestore.undo).toMatchObject({ kind: "create", checkout: { worktreeId: "wt-b" } });
    const createUndone = await applyFileUndo(client, "project-1", createRestore.undo);
    expect(createUndone.ok).toBe(true);
    expect(files.get("wt-b")?.content).toBe("wt-original\n");
    expect(files.get("main")?.content).toBe("main-bytes\n");

    // 3. delete fallback undo (base state is absent, restored state is content)
    files.set("wt-b", { content: "restored-over-absent\n", sha256: "sha-restored-3" });
    const wtAbsentBuffer = {
      ...loadedBuffer(),
      fileId: "file-wt-b",
      branchId: "worktree:wt-b",
      worktreeId: "wt-b",
      baseSha256: null,
      loadError: "Source file not found",
    };
    vi.mocked(client.restoreProjectSourceVersion).mockResolvedValueOnce({
      version_id: "v-recreated",
      file_id: wtAbsentBuffer.fileId,
      root_id: wtAbsentBuffer.rootId,
      path: wtAbsentBuffer.path,
      state: "content",
      sha256: "sha-restored-3",
      changed: true,
    });
    const deleteRestore = await restoreRetainedVersion({
      client,
      projectId: "project-1",
      buffer: wtAbsentBuffer,
      history: { ...baseHistory, current: { state: "absent" } },
      versionId: "v-recreated",
    });
    expect(deleteRestore.ok).toBe(true);
    if (!deleteRestore.ok || !deleteRestore.undo) throw new Error("expected delete undo");
    expect(deleteRestore.undo).toMatchObject({ kind: "delete", checkout: { worktreeId: "wt-b" } });
    const deleteUndone = await applyFileUndo(client, "project-1", deleteRestore.undo);
    expect(deleteUndone.ok).toBe(true);
    expect(files.get("wt-b")).toBeNull();
    expect(files.get("main")?.content).toBe("main-bytes\n");
  });

  it("refuses version and commit restore on outside tabs while allowing normal tabs", () => {
    const projectId = "project-outside-restore";
    recordOutsideRoot(projectId, "outside-root");
    try {
      const history = {
        status: "ready" as const,
        gitStatus: "ready" as const,
        current: { state: "content" as const, sha256: "current-sha" },
        versions: [],
        commits: [],
        arrivals: [],
        gitHistoryState: "available" as const,
        trackedSince: null,
        nextVersionsCursor: null,
        nextGitCursor: null,
        loadingMore: false,
      };
      const normalBuf = { ...loadedBuffer(), rootId: "r1", fileId: "file-1", baseSha256: "current-sha" };
      const outsideBuf = { ...loadedBuffer(), rootId: "outside-root", fileId: "file-out", baseSha256: "current-sha" };
      const versionRow = {
        kind: "version" as const,
        version: {
          id: "v-1",
          file_id: "file-out",
          root_id: "outside-root",
          path: "tmp/a.ts",
          op: "write",
          created_at: "2026-08-23T10:00:00Z",
          state: "content" as const,
          capture_state: "stored" as const,
          content_sha256: "older-sha",
          size_bytes: 5,
        } as unknown as SourceFileVersion,
      };
      const commitRow = {
        kind: "commit" as const,
        entry: {
          commit: {
            commit: "abc1234567",
            subject: "init",
            authored_at: "2026-08-23T10:00:00Z",
            committed_at: "2026-08-23T10:00:00Z",
            source_path: "tmp/a.ts",
            blob_oid: "blob-1",
          },
          previousBlobOid: null,
        },
      };

      expect(versionRestoreDisabledReason({ projectId, buffer: normalBuf, history, version: selected(), restoring: false })).toBeNull();
      expect(listedRestoreDisabledReason({ projectId, buffer: normalBuf, history, restoring: false, row: versionRow })).toBeNull();
      expect(listedRestoreDisabledReason({ projectId, buffer: normalBuf, history, restoring: false, row: commitRow })).toBeNull();

      expect(versionRestoreDisabledReason({ projectId, buffer: outsideBuf, history, version: selected(), restoring: false })).not.toBeNull();
      expect(listedRestoreDisabledReason({ projectId, buffer: outsideBuf, history, restoring: false, row: versionRow })).not.toBeNull();
      expect(listedRestoreDisabledReason({ projectId, buffer: outsideBuf, history, restoring: false, row: commitRow })).not.toBeNull();
    } finally {
      clearOutsideRoot(projectId);
    }
  });
});
