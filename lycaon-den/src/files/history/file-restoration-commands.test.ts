// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from "vitest";
import { stubClient } from "../../test/client-fixture.ts";
import { loadedBuffer, resetProjectFilesViewTest } from "../components/project-files-view-test-harness.ts";
import { createFileRestoration } from "./file-restoration-commands.ts";
import { getFileUndoToast } from "./file-undo-toast.ts";
import { restoreRetainedVersion } from "./file-version-restore.ts";
import type { FileVersionHistory, FileVersionView } from "./file-version.ts";

vi.mock("./file-version-restore.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./file-version-restore.ts")>();
  return {
    ...actual,
    restoreRetainedVersion: vi.fn(actual.restoreRetainedVersion),
  };
});

function versionFixture(): FileVersionView {
  return {
    versionId: "version-old",
    fileId: "file-main",
    rootId: "r1",
    path: "src/main.ts",
    op: "write",
    ts: "2026-08-23T10:00:00Z",
    beforeAvailability: "available",
    sha256: "older-sha",
    sizeBytes: 6,
    availability: "available",
    source: { kind: "text", before: "oldest\n", after: "older\n" },
  };
}

function readyHistory(sha256: string | null): FileVersionHistory {
  return {
    status: "ready",
    gitStatus: "ready",
    current: { state: "content", sha256: sha256 ?? undefined },
    versions: [],
    commits: [],
    arrivals: [],
    gitHistoryState: "available",
    trackedSince: null,
    nextVersionsCursor: null,
    nextGitCursor: null,
    loadingMore: false,
  };
}

describe("createFileRestoration undo toast handling", () => {
  beforeEach(resetProjectFilesViewTest);

  it("shows an undo toast when version restore returns undo and skips it when undo is omitted", async () => {
    const bufferWithEncoding = { ...loadedBuffer(), branchId: "", fileId: "file-main", encoding: "utf-8" as const };
    const restoreWithVersion = vi.fn().mockResolvedValue({
      version_id: "version-old",
      previous_version_id: "version-prev",
      file_id: bufferWithEncoding.fileId,
      root_id: bufferWithEncoding.rootId,
      path: bufferWithEncoding.path,
      state: "content",
      sha256: "older-sha",
      changed: true,
    });
    const setRestoringVersion = vi.fn();
    const setSaveError = vi.fn();
    const returnToCurrent = vi.fn();
    const reloadBuffer = vi.fn();
    const refreshScopeMarks = vi.fn(async () => undefined);

    const commandsWithUndo = createFileRestoration({
      projectId: () => "project-with-undo",
      client: () => stubClient({ restoreProjectSourceVersion: restoreWithVersion }),
      sourceSessionId: () => undefined,
      activeBuffer: () => bufferWithEncoding,
      versionHistoryForBuffer: () => readyHistory(bufferWithEncoding.baseSha256),
      restoringVersion: () => false,
      setRestoringVersion,
      setSaveError,
      returnToCurrent,
      reloadBuffer,
      refreshScopeMarks,
    });
    await commandsWithUndo.runSelectedVersionRestore(bufferWithEncoding, versionFixture());
    expect(getFileUndoToast("project-with-undo")?.undo).toHaveLength(1);
    expect(returnToCurrent).toHaveBeenCalledExactlyOnceWith(bufferWithEncoding.key);
    expect(reloadBuffer).toHaveBeenCalledExactlyOnceWith(bufferWithEncoding.key);
    expect(refreshScopeMarks).toHaveBeenCalledOnce();
    vi.clearAllMocks();

    vi.mocked(restoreRetainedVersion).mockResolvedValueOnce({
      ok: true,
      label: "Restored main.ts from version history",
    });
    const commandsWithoutUndo = createFileRestoration({
      projectId: () => "project-no-undo",
      client: () => stubClient(),
      sourceSessionId: () => undefined,
      activeBuffer: () => bufferWithEncoding,
      versionHistoryForBuffer: () => readyHistory(bufferWithEncoding.baseSha256),
      restoringVersion: () => false,
      setRestoringVersion,
      setSaveError,
      returnToCurrent,
      reloadBuffer,
      refreshScopeMarks,
    });
    await commandsWithoutUndo.runSelectedVersionRestore(bufferWithEncoding, versionFixture());
    expect(getFileUndoToast("project-no-undo")).toBeNull();
    expect(setSaveError).toHaveBeenCalledWith(null);
    expect(setSaveError).not.toHaveBeenCalledWith(expect.any(String));
    expect(setRestoringVersion).toHaveBeenLastCalledWith(false);
    expect(returnToCurrent).toHaveBeenCalledExactlyOnceWith(bufferWithEncoding.key);
    expect(reloadBuffer).toHaveBeenCalledExactlyOnceWith(bufferWithEncoding.key);
    expect(refreshScopeMarks).toHaveBeenCalledOnce();
  });
});
