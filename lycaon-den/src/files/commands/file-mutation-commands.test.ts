import { publishProjectFolders } from "../source/project-checkout-test-fixture.ts";
import { createRoot, flush } from "solid-js";
import { afterEach, beforeEach, expect, it, onTestFinished, vi } from "vitest";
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
  const key = openFilesBuffer(project, { intent: "permanent", rootId: root, rootLabel: "repo", path });
  applyFilesBufferLoad(project, key, {
    file_id: "", version_id: "", workspace_id: "workspace", workspace_kind: "project",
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

beforeEach(() => publishProjectFolders(project, root));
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
    operationId: selection.operationId, rootId: root, recursive: true, sessionId: "chat", checkoutTarget: "project",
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

it("revokes deleteGuard on failed save across multiple dirty files so later clean state does not silently delete and explicit retry works", async () => {
  const first = dirtyFile("drafts/first.md");
  const second = dirtyFile("drafts/second.md");
  let failSecond = true;
  const cleanBuffer = (key: string, path: string) =>
    applyFilesBufferLoad(project, key, {
      file_id: "", version_id: "", workspace_id: "workspace", workspace_kind: "project",
      path, content: "saved", writable: true, size_bytes: 5, sha256: "saved",
      over_limit: false, binary: false,
    });
  const performSave = vi.fn(async (key: string) => {
    if (key === first) {
      cleanBuffer(first, "drafts/first.md");
      return true;
    }
    if (failSecond) return false;
    cleanBuffer(second, "drafts/second.md");
    return true;
  });

  const deleteProjectSource = vi.fn(async () => {});
  const models = createRoot(dispose => {
    onTestFinished(dispose);
    const confirmations = createFileConfirmations({
      projectId: () => project,
      state: () => projectFilesState(project),
      closeBuffer: (key, options) => closeFilesBuffer(project, key, options),
      closeBuffers: (keys, options) => closeFilesBuffers(project, keys, options),
      reloadBuffer: vi.fn(), discardBuffer: vi.fn(), performSave,
      saveable: () => true, setSaveError: vi.fn(),
    });
    confirmations.observeDeleteGuard();
    const client = stubClient({ deleteProjectSource });
    const mutations = createFileMutationCommands({
      projectId: () => project, client: () => client, sourceSessionId: () => "chat",
      directoryEntries: () => [], noteLifecycleChange: vi.fn(), reportHistoryFailure: vi.fn(),
      lifecycleHooks: () => ({
        guardDirtyUnderPath: async (rootId, path) => {
          if (!dirtyFilesBuffersUnderPath(project, rootId, path).length) return "proceed";
          return new Promise(resolve => confirmations.setDeleteGuard({ rootId, path, resolve }));
        },
        confirmChange: vi.fn(), rootLabelFor: () => "repo",
      }),
    });
    return { confirmations, mutations };
  });
  models.mutations.setTrashConfirm(selection);
  flush();

  const firstAttempt = models.mutations.runTrashDelete(selection);
  flush();
  expect(models.confirmations.confirm()).toEqual({ intent: "close", key: first });

  // First file saves and advances to second file.
  models.confirmations.onConfirmSave();
  await vi.waitFor(() => expect(models.confirmations.confirm()).toEqual({ intent: "close", key: second }));

  // Second file save fails -> guard is revoked immediately and delete resolves cancelled.
  models.confirmations.onConfirmSave();
  await firstAttempt;
  flush();
  expect(models.confirmations.deleteGuard()).toBeNull();
  expect(models.mutations.trashBusy()).toBe(false);
  expect(deleteProjectSource).not.toHaveBeenCalled();

  // Later cleaning second file during normal editing must NOT trigger a surprise deletion.
  cleanBuffer(second, "drafts/second.md");
  flush();
  await Promise.resolve();
  expect(deleteProjectSource).not.toHaveBeenCalled();

  // Re-dirtying second and explicitly retrying succeeds cleanly.
  applyFilesBufferDraft(project, second, "updated");
  failSecond = false;
  models.mutations.setTrashConfirm(selection);
  const retryAttempt = models.mutations.runTrashDelete(selection);
  flush();
  expect(models.confirmations.confirm()).toEqual({ intent: "close", key: second });
  models.confirmations.onConfirmSave();
  await retryAttempt;
  expect(deleteProjectSource).toHaveBeenCalledTimes(1);
});

it("revokes only the captured guard when an older save rejects after a replacement delete guard was installed", async () => {
  const first = dirtyFile("drafts/first.md");
  const other = dirtyFile("other/second.md");
  let rejectOldSave!: (error: Error) => void;
  const performSave = vi.fn((key: string) => {
    if (key === first) {
      return new Promise<boolean>((_resolve, reject) => { rejectOldSave = reject; });
    }
    return Promise.resolve(true);
  });

  const deleteProjectSource = vi.fn(async () => {});
  const models = createRoot(dispose => {
    onTestFinished(dispose);
    const confirmations = createFileConfirmations({
      projectId: () => project,
      state: () => projectFilesState(project),
      closeBuffer: (key, options) => closeFilesBuffer(project, key, options),
      closeBuffers: (keys, options) => closeFilesBuffers(project, keys, options),
      reloadBuffer: vi.fn(), discardBuffer: vi.fn(), performSave,
      saveable: () => true, setSaveError: vi.fn(),
    });
    confirmations.observeDeleteGuard();
    const client = stubClient({ deleteProjectSource });
    const mutations = createFileMutationCommands({
      projectId: () => project, client: () => client, sourceSessionId: () => "chat",
      directoryEntries: () => [], noteLifecycleChange: vi.fn(), reportHistoryFailure: vi.fn(),
      lifecycleHooks: () => ({
        guardDirtyUnderPath: async (rootId, path) => {
          if (!dirtyFilesBuffersUnderPath(project, rootId, path).length) return "proceed";
          return new Promise(resolve => confirmations.setDeleteGuard({ rootId, path, resolve }));
        },
        confirmChange: vi.fn(), rootLabelFor: () => "repo",
      }),
    });
    return { confirmations, mutations };
  });

  const firstDelete = models.mutations.runTrashDelete(selection);
  flush();
  expect(models.confirmations.confirm()).toEqual({ intent: "close", key: first });
  models.confirmations.onConfirmSave();

  // Replacement delete guard cancels firstDelete and installs guard for "other".
  const otherSelection: TrashConfirmState = {
    ...selection, operationId: "delete-op-other", path: "other", name: "other",
  };
  const replacementDelete = models.mutations.runTrashDelete(otherSelection);
  await firstDelete;
  flush();
  expect(models.confirmations.deleteGuard()?.path).toBe("other");
  expect(models.confirmations.confirm()).toEqual({ intent: "close", key: other });

  // Late rejection of the old save MUST NOT revoke the replacement guard or close its confirmation.
  rejectOldSave(new Error("old save failed"));
  await Promise.resolve();
  await Promise.resolve();
  flush();
  expect(models.confirmations.deleteGuard()?.path).toBe("other");
  expect(models.confirmations.confirm()).toEqual({ intent: "close", key: other });

  // Discarding "other" completes the replacement delete cleanly.
  models.confirmations.onConfirmDiscard();
  await replacementDelete;
  expect(deleteProjectSource).toHaveBeenCalledExactlyOnceWith(project, "other", {
    operationId: otherSelection.operationId, rootId: root, recursive: true, sessionId: "chat", checkoutTarget: "project",
  });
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

it.each([
  ["success", (resolve: (ok: boolean) => void) => resolve(true)],
  ["false", (resolve: (ok: boolean) => void) => resolve(false)],
  ["rejection", (_resolve: (ok: boolean) => void, reject: (err: Error) => void) => reject(new Error("late save error"))],
] as const)("ignores stale editor-action save %s after supersession and prevents promise leaks", async (_label, finishFirst) => {
  const first = dirtyFile("drafts/first.md");
  const second = dirtyFile("drafts/second.md");
  let resolveFirst!: (ok: boolean) => void;
  let rejectFirst!: (err: Error) => void;
  const performSave = vi.fn((key: string) => {
    if (key === first) {
      return new Promise<boolean>((resolve, reject) => {
        resolveFirst = resolve;
        rejectFirst = reject;
      });
    }
    return Promise.resolve(true);
  });

  const confirmations = createRoot((dispose) => {
    onTestFinished(dispose);
    return createFileConfirmations({
      projectId: () => project,
      state: () => projectFilesState(project),
      closeBuffer: (key, options) => closeFilesBuffer(project, key, options),
      closeBuffers: (keys, options) => closeFilesBuffers(project, keys, options),
      reloadBuffer: vi.fn(),
      discardBuffer: vi.fn(),
      performSave,
      saveable: () => true,
      setSaveError: vi.fn(),
    });
  });

  const actionA = confirmations.ensureCleanDiskForEditorAction(first);
  flush();
  confirmations.onConfirmSave();

  // Superseding with action B immediately cancels action A (no leaked promise).
  const actionB = confirmations.ensureCleanDiskForEditorAction(second);
  await expect(actionA).resolves.toBe("cancel");

  let settledB: string | null = null;
  void actionB.then((result) => { settledB = result; });

  // Stale completion of action A's save must neither authorize nor cancel action B.
  finishFirst(resolveFirst, rejectFirst);
  await Promise.resolve();
  await Promise.resolve();
  flush();
  expect(settledB).toBeNull();
  expect(confirmations.confirm()).toEqual({ intent: "editor-action", key: second });

  // Completing action B proceeds cleanly.
  confirmations.onConfirmSave();
  await expect(actionB).resolves.toBe("proceed");
});

it("does not close a buffer or clear a replacement dialog on stale close or bulk-close save completion", async () => {
  const first = dirtyFile("drafts/first.md");
  const second = dirtyFile("drafts/second.md");
  let resolveCloseSave!: (ok: boolean) => void;
  let resolveBulkSave!: (ok: boolean) => void;
  let saveStep = 0;
  const performSave = vi.fn(() => {
    saveStep++;
    if (saveStep === 1) return new Promise<boolean>((resolve) => { resolveCloseSave = resolve; });
    return new Promise<boolean>((resolve) => { resolveBulkSave = resolve; });
  });
  const closeBuffer = vi.fn((key: string, options?: { discardDraft?: boolean }) => closeFilesBuffer(project, key, options));
  const closeBuffers = vi.fn((keys: string[], options?: { discardDraft?: boolean }) => closeFilesBuffers(project, keys, options));

  const confirmations = createRoot((dispose) => {
    onTestFinished(dispose);
    return createFileConfirmations({
      projectId: () => project,
      state: () => projectFilesState(project),
      closeBuffer,
      closeBuffers,
      reloadBuffer: vi.fn(),
      discardBuffer: vi.fn(),
      performSave,
      saveable: () => true,
      setSaveError: vi.fn(),
    });
  });

  // Single-tab close save cancelled and replaced by another close prompt.
  confirmations.requestCloseTab(first);
  flush();
  confirmations.onConfirmSave();
  confirmations.onConfirmCancel();
  confirmations.requestCloseTab(second);
  flush();
  resolveCloseSave(true);
  await Promise.resolve();
  await Promise.resolve();
  expect(closeBuffer).not.toHaveBeenCalled();
  expect(confirmations.confirm()).toEqual({ intent: "close", key: second });

  // Bulk-close save cancelled before completion must not close buffers or clear a replacement prompt.
  confirmations.setBulkClose({ keys: [first, second], dirtyKeys: [first] });
  confirmations.setConfirm({ intent: "bulk-close", fileNames: ["first.md"] });
  flush();
  confirmations.onConfirmSave();
  confirmations.onConfirmCancel();
  confirmations.requestCloseTab(second);
  flush();
  resolveBulkSave(true);
  await Promise.resolve();
  await Promise.resolve();
  expect(closeBuffers).not.toHaveBeenCalled();
  expect(confirmations.confirm()).toEqual({ intent: "close", key: second });
});

it.each([
  ["requestCloseTab", (c: ReturnType<typeof createFileConfirmations>, key: string) => c.requestCloseTab(key)],
  ["requestReload", (c: ReturnType<typeof createFileConfirmations>, key: string) => c.requestReload(key)],
  ["requestDiscard", (c: ReturnType<typeof createFileConfirmations>, key: string) => c.requestDiscard(key)],
  ["setConfirm(bulk-close)", (c: ReturnType<typeof createFileConfirmations>, key: string) => {
    c.setBulkClose({ keys: [key], dirtyKeys: [key] });
    c.setConfirm({ intent: "bulk-close", fileNames: ["second.md"] });
  }],
] as const)("cancels a pending editor-action prompt when %s supersedes it", async (_label, supersede) => {
  const first = dirtyFile("drafts/first.md");
  const second = dirtyFile("drafts/second.md");
  const confirmations = createRoot((dispose) => {
    onTestFinished(dispose);
    return createFileConfirmations({
      projectId: () => project,
      state: () => projectFilesState(project),
      closeBuffer: (key, options) => closeFilesBuffer(project, key, options),
      closeBuffers: (keys, options) => closeFilesBuffers(project, keys, options),
      reloadBuffer: vi.fn(),
      discardBuffer: vi.fn(async () => undefined),
      performSave: vi.fn(async () => true),
      saveable: () => true,
      setSaveError: vi.fn(),
    });
  });

  const actionA = confirmations.ensureCleanDiskForEditorAction(first);
  flush();
  expect(confirmations.confirm()).toEqual({ intent: "editor-action", key: first });

  supersede(confirmations, second);
  flush();
  await expect(actionA).resolves.toBe("cancel");
});

it("distinguishes own in-flight discard from true supersession and ignores stale discard completion", async () => {
  const first = dirtyFile("drafts/first.md");
  const second = dirtyFile("drafts/second.md");
  let resolveOwnDiscard!: () => void;
  let resolveStaleReloadDiscard!: () => void;
  let discardStep = 0;
  const discardBuffer = vi.fn(() => {
    discardStep++;
    if (discardStep === 1) return new Promise<void>((resolve) => { resolveOwnDiscard = resolve; });
    return new Promise<void>((resolve) => { resolveStaleReloadDiscard = resolve; });
  });
  const reloadBuffer = vi.fn();
  const setSaveError = vi.fn();

  const confirmations = createRoot((dispose) => {
    onTestFinished(dispose);
    return createFileConfirmations({
      projectId: () => project,
      state: () => projectFilesState(project),
      closeBuffer: (key, options) => closeFilesBuffer(project, key, options),
      closeBuffers: (keys, options) => closeFilesBuffers(project, keys, options),
      reloadBuffer,
      discardBuffer,
      performSave: vi.fn(async () => true),
      saveable: () => true,
      setSaveError,
    });
  });

  // 1. Own in-flight discard for editor-action dismisses dialog without cancelling actionA, then proceeds.
  const actionA = confirmations.ensureCleanDiskForEditorAction(first);
  flush();
  confirmations.onConfirmDiscard();
  flush();
  expect(confirmations.confirm()).toBeNull();
  resolveOwnDiscard();
  await expect(actionA).resolves.toBe("proceed");

  // 2. Stale reload discard superseded by a newer confirmation must not clear newer errors or reload.
  setSaveError.mockClear();
  confirmations.requestReload(first);
  flush();
  confirmations.onConfirmDiscard();
  confirmations.requestCloseTab(second);
  flush();
  resolveStaleReloadDiscard();
  await Promise.resolve();
  await Promise.resolve();
  expect(reloadBuffer).not.toHaveBeenCalled();
  expect(setSaveError).not.toHaveBeenCalled();
  expect(confirmations.confirm()).toEqual({ intent: "close", key: second });
});

it("rejected discard cancels only its own waiting editor action without cancelling a newer one", async () => {
  const first = dirtyFile("drafts/first.md");
  const second = dirtyFile("drafts/second.md");
  let rejectFirstDiscard!: (err: Error) => void;
  let resolveSecondDiscard!: () => void;
  let step = 0;
  const discardBuffer = vi.fn(() => {
    step++;
    if (step === 1) return new Promise<void>((_res, rej) => { rejectFirstDiscard = rej; });
    return new Promise<void>((res) => { resolveSecondDiscard = res; });
  });
  const setSaveError = vi.fn();
  const confirmations = createRoot((dispose) => {
    onTestFinished(dispose);
    return createFileConfirmations({
      projectId: () => project,
      state: () => projectFilesState(project),
      closeBuffer: (key, options) => closeFilesBuffer(project, key, options),
      closeBuffers: (keys, options) => closeFilesBuffers(project, keys, options),
      reloadBuffer: vi.fn(),
      discardBuffer,
      performSave: vi.fn(async () => true),
      saveable: () => true,
      setSaveError,
    });
  });

  const actionA = confirmations.ensureCleanDiskForEditorAction(first);
  flush();
  confirmations.onConfirmDiscard();
  flush();

  // Start a newer editor action B before A's discard rejects.
  const actionB = confirmations.ensureCleanDiskForEditorAction(second);
  flush();
  confirmations.onConfirmDiscard();
  flush();

  rejectFirstDiscard(new Error("first discard failed"));
  await expect(actionA).resolves.toBe("cancel");
  expect(setSaveError).not.toHaveBeenCalled();

  resolveSecondDiscard();
  await expect(actionB).resolves.toBe("proceed");
});

it("confirming a foreign-delete bulk close closes only the asked-about buffers, keeping other checkouts and worker files open", async () => {
  const primary = openFilesBuffer(project, {
    intent: "permanent",
    rootId: root,
    rootLabel: "repo",
    path: "shared.ts",
    branchId: "",
  });
  applyFilesBufferLoad(project, primary, {
    file_id: "", version_id: "", workspace_id: "workspace", workspace_kind: "project",
    path: "shared.ts", content: "base", writable: true, size_bytes: 4, sha256: "base",
    over_limit: false, binary: false,
  });
  applyFilesBufferDraft(project, primary, "draft");
  const siblingKey = openFilesBuffer(project, {
    intent: "permanent",
    rootId: root,
    rootLabel: "repo",
    path: "shared.ts",
    branchId: "worktree:wt-sibling",
    worktreeId: "wt-sibling",
  });
  const workerKey = openFilesBuffer(project, {
    intent: "permanent",
    rootId: root,
    rootLabel: "repo",
    path: "shared.ts",
    jobId: "job-1",
    workspaceKey: "worker:job-1",
  });
  expect(primary).not.toBe(siblingKey);
  expect(primary).not.toBe(workerKey);

  const confirmations = createRoot((dispose) => {
    onTestFinished(dispose);
    return createFileConfirmations({
      projectId: () => project,
      state: () => projectFilesState(project),
      closeBuffer: (key, options) => closeFilesBuffer(project, key, options),
      closeBuffers: (keys, options) => closeFilesBuffers(project, keys, options),
      reloadBuffer: vi.fn(),
      discardBuffer: vi.fn(async () => undefined),
      performSave: vi.fn(async () => true),
      saveable: () => true,
      setSaveError: vi.fn(),
    });
  });

  confirmations.setBulkClose({
    keys: [primary],
    dirtyKeys: [primary],
  });
  confirmations.setConfirm({ intent: "bulk-close", fileNames: ["shared.ts"] });
  flush();
  confirmations.onConfirmDiscard();
  flush();

  expect(projectFilesState(project).byKey[primary]).toBeUndefined();
  expect(projectFilesState(project).byKey[siblingKey]).toBeDefined();
  expect(projectFilesState(project).byKey[workerKey]).toBeDefined();
});
