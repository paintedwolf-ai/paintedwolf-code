import { createRoot, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { mergeApplyPayload, type BufferMergeModel } from "./buffer-merge.ts";
import { createFileMergeCommands } from "./file-merge-commands.ts";
import { filesBufferText, projectFilesState, setFilesStore } from "./files-buffer-state.ts";
import { applyFilesBufferDraft, applyFilesBufferLoad } from "./project-files-buffer-io.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "./project-files-buffer-lifecycle.ts";
import { fileBufferKey } from "../components/project-files-model.ts";

const resolveEditorConflictMock = vi.fn();

vi.mock("./editor-document.ts", () => ({
  resolveEditorConflict: (...args: unknown[]) => resolveEditorConflictMock(...args),
  editorReplica: vi.fn(),
  discardEditorDocument: vi.fn(),
  evictEditorDocument: vi.fn(),
  scheduleEditorDocumentDraft: vi.fn(),
  flushEditorDocumentDraft: vi.fn(async () => undefined),
  forgetEditorDocument: vi.fn(),
  retainEditorDocument: vi.fn(),
}));

vi.mock("./files-draft-sync.ts", () => ({
  flushFilesDraftSyncFor: vi.fn(),
  cancelFilesDraftSyncFor: vi.fn(),
  resetFilesDraftSyncForTests: vi.fn(),
}));

describe("buffer-merge", () => {
  const model: BufferMergeModel = {
    bufferKey: fileBufferKey("r1", "src/a.ts"),
    mine: "line1\nmine\n",
    theirs: "line1\ntheirs\n",
    documentRevision: 1,
    theirsSha256: "disk-sha",
  };

  it("Apply payload uses merged mine + fresh disk sha", () => {
    expect(mergeApplyPayload(model, "line1\nmixed\n")).toEqual({
      bufferKey: fileBufferKey("r1", "src/a.ts"),
      content: "line1\nmixed\n",
      documentRevision: 1,
      baseSha256: "disk-sha",
    });
  });

  it("Cancel path preserves draft bytes (model.mine untouched by helpers)", () => {
    const draft = model.mine;
    mergeApplyPayload(model, "ignored\n");
    expect(model.mine).toBe(draft);
  });

  afterEach(resetProjectFilesForTests);

  it("refuses a concurrent second applyMerge while saving and keeps merge open with error on failed conflict reload", async () => {
    const pid = "merge-proj";
    const key = openFilesBuffer(pid, {
      intent: "permanent",
      rootId: "r1",
      rootLabel: "repo",
      path: "src/a.ts",
      fileId: "f1",
      documentId: "doc-merge-1",
    });
    applyFilesBufferLoad(pid, key, {
      file_id: "f1",
      version_id: "v1",
      workspace_id: "ws-1",
      workspace_kind: "project",
      path: "src/a.ts",
      content: "base\n",
      encoding: "utf-8",
      over_limit: false,
      writable: true,
      binary: false,
      size_bytes: 5,
      sha256: "sha-base",
    });
    applyFilesBufferDraft(pid, key, "mine-draft\n");
    setFilesStore(pid, (state) => {
      state.byKey[key]!.documentRevision = 2;
    });

    let rejectResolve!: (err: unknown) => void;
    resolveEditorConflictMock.mockReset();
    resolveEditorConflictMock.mockImplementation(
      () => new Promise<never>((_res, rej) => { rejectResolve = rej; }),
    );
    const getProjectSource = vi.fn(async () => {
      throw new Error("disk reload failed");
    });
    const setSaveError = vi.fn();
    const client = stubClient({
      getProjectSource,
    });

    let commands!: ReturnType<typeof createFileMergeCommands>;
    const dispose = createRoot((d) => {
      commands = createFileMergeCommands({
        projectId: () => pid,
        client: () => client,
        sourceSessionId: () => "sess-1",
        state: () => projectFilesState(pid),
        refreshScopeMarks: async () => undefined,
        setSaveError,
      });
      return d;
    });
    try {
      const initialModel: BufferMergeModel = {
        bufferKey: key,
        mine: "mine-draft\n",
        theirs: "disk-v2\n",
        documentRevision: 2,
        theirsSha256: "sha-disk-2",
      };
      commands.setMergeModel(initialModel);

      // Cancelling merge retains draft bytes and saves nothing.
      commands.setMergeModel(null);
      expect(filesBufferText(projectFilesState(pid).byKey[key]!)).toBe("mine-draft\n");
      expect(resolveEditorConflictMock).not.toHaveBeenCalled();

      // Reopen merge, start first apply, and verify a second concurrent apply is refused.
      commands.setMergeModel(initialModel);
      const payload = mergeApplyPayload(initialModel, "merged\n");
      const first = commands.applyMerge(payload);
      const second = commands.applyMerge(payload);
      await second;
      flush();
      expect(commands.mergeApplying()).toBe(true);
      expect(resolveEditorConflictMock).toHaveBeenCalledTimes(1);

      // Conflict followed by failed disk reload keeps merge open and surfaces the error.
      rejectResolve(new LycaonApiError("Conflict", 409, "source_write_conflict"));
      await first;
      flush();
      expect(commands.mergeApplying()).toBe(false);
      expect(commands.mergeModel()).toEqual(initialModel);
      expect(commands.mergeNote()).toBeTruthy();
      expect(setSaveError).toHaveBeenCalled();
    } finally {
      dispose();
    }
  });
});
