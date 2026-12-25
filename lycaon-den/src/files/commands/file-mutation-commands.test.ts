import { createRoot, flush } from "solid-js";
import { afterEach, expect, it, onTestFinished, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { projectFilesState } from "../documents/files-buffer-state.ts";
import { applyFilesBufferDraft, applyFilesBufferLoad } from "../documents/project-files-buffer-io.ts";
import {
  closeFilesBuffer,
  closeFilesBuffers,
  dirtyFilesBuffersUnderPath,
  openFilesBuffer,
  resetProjectFilesForTests,
} from "../documents/project-files-buffer-lifecycle.ts";
import { createFileConfirmations } from "./file-confirmations.ts";
import { createFileMutationCommands } from "./file-mutation-commands.ts";
import type { TrashConfirmState } from "./MoveToTrashDialog.tsx";

const project = "trash-commands";
const root = "root";
const selection: TrashConfirmState = {
  operationId: "delete-operation",
  sessionId: "chat",
  rootId: root,
  path: "drafts",
  name: "drafts",
  isDir: true,
  body: "Move drafts and its contents to trash.",
};

function dirtyFile(path: string) {
  const key = openFilesBuffer(project, { intent: "permanent", rootId: root, rootLabel: "repo", fileId: `file-${path}`, path });
  applyFilesBufferLoad(project, key, {
    file_id: `file-${path}`, version_id: "", workspace_id: "workspace", workspace_kind: "project",
    path, content: "base", writable: true, size_bytes: 4, sha256: "base",
    over_limit: false, binary: false,
  });
  applyFilesBufferDraft(project, key, "draft");
  return key;
}

function fixture() {
  const deleteProjectSource = vi.fn(async () => {});
  const retrySourceOperation = vi.fn(async () => {});
  const confirmChange = vi.fn();
  const noteLifecycleChange = vi.fn();
  const models = createRoot(dispose => {
    onTestFinished(dispose);
    const confirmations = createFileConfirmations({
      projectId: () => project,
      state: () => projectFilesState(project),
      closeBuffer: (key, options) => closeFilesBuffer(project, key, options),
      closeBuffers: (keys, options) => closeFilesBuffers(project, keys, options),
      reloadBuffer: vi.fn(), discardBuffer: vi.fn(), performSave: vi.fn(),
      saveable: () => true, setSaveError: vi.fn(),
    });
    confirmations.observeDeleteGuard();
    const client = stubClient({ deleteProjectSource, retrySourceOperation });
    const mutations = createFileMutationCommands({
      projectId: () => project, client: () => client, sourceSessionId: () => "chat",
      directoryEntries: () => [], noteLifecycleChange, reportHistoryFailure: vi.fn(),
      lifecycleHooks: () => ({
        guardDirtyUnderPath: async (rootId, path) => {
          if (!dirtyFilesBuffersUnderPath(project, rootId, path).length) return "proceed";
          return new Promise(resolve => confirmations.setDeleteGuard({ rootId, path, resolve }));
        },
        confirmChange, rootLabelFor: () => "repo",
      }),
    });
    return { confirmations, mutations };
  });
  models.mutations.setTrashConfirm(selection);
  flush();
  return { ...models, deleteProjectSource, retrySourceOperation, confirmChange, noteLifecycleChange };
}

afterEach(resetProjectFilesForTests);

it("waits for every dirty file in the selected folder before deleting", async () => {
  const first = dirtyFile("drafts/first.md");
  const second = dirtyFile("drafts/second.md");
  const unrelated = dirtyFile("other.md");
  const f = fixture();
  const moving = f.mutations.runTrashDelete(selection);
  flush();
  expect(f.confirmations.confirm()).toEqual({ intent: "close", key: first });
  expect(f.deleteProjectSource).not.toHaveBeenCalled();

  f.confirmations.onConfirmDiscard();
  flush();
  expect(f.confirmations.confirm()).toEqual({ intent: "close", key: second });
  expect(f.deleteProjectSource).not.toHaveBeenCalled();

  f.confirmations.onConfirmDiscard();
  await moving;
  flush();
  expect(f.deleteProjectSource).toHaveBeenCalledExactlyOnceWith(project, "drafts", {
    operationId: selection.operationId, rootId: root, recursive: true, sessionId: "chat",
  });
  expect(f.confirmChange).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ path: "drafts", op: "delete" }));
  expect(f.noteLifecycleChange).toHaveBeenCalledExactlyOnceWith("Moved drafts to trash");
  expect(f.mutations.trashConfirm()).toBeNull();
  expect(projectFilesState(project).order).toEqual([unrelated]);
  expect(projectFilesState(project).byKey[unrelated]?.dirty).toBe(true);
});

it("preserves the draft and cancels before the host when the reader keeps editing", async () => {
  const key = dirtyFile("drafts/first.md");
  const f = fixture();
  const moving = f.mutations.runTrashDelete(selection);
  flush();
  expect(f.confirmations.confirm()).toEqual({ intent: "close", key });
  f.confirmations.onConfirmCancel();
  await moving;
  flush();

  expect(f.deleteProjectSource).not.toHaveBeenCalled();
  expect(f.confirmChange).not.toHaveBeenCalled();
  expect(f.mutations.trashConfirm()).toBeNull();
  expect(projectFilesState(project).byKey[key]?.dirty).toBe(true);
});

it("retries the exact failed operation and keeps the host explanation until then", async () => {
  const f = fixture();
  f.deleteProjectSource.mockRejectedValueOnce(
    new LycaonApiError("Trash unavailable", 500, "source_trash_failed", {
      retryable: true, suggestedAction: "Check disk space.",
    }),
  );
  await f.mutations.runTrashDelete(selection);
  flush();
  expect(f.confirmChange).not.toHaveBeenCalled();
  const refused = f.mutations.trashConfirm()!;
  expect(refused).toMatchObject({
    operationId: selection.operationId, error: "Trash unavailable",
    retryable: true, suggestedAction: "Check disk space.",
  });

  await f.mutations.runTrashDelete(refused);
  flush();
  expect(f.deleteProjectSource).toHaveBeenCalledOnce();
  expect(f.retrySourceOperation).toHaveBeenCalledExactlyOnceWith(project, selection.operationId);
  expect(f.confirmChange).toHaveBeenCalledOnce();
  expect(f.mutations.trashConfirm()).toBeNull();
});
