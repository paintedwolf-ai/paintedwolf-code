import { createEffect, createSignal } from "solid-js";
import { sourceSaveErrorMessage } from "../../components/source/editor/source-editor-model.ts";
import { type UnsavedChangesIntent } from "../../components/source/editor/UnsavedChangesDialog.tsx";
import { getFilesEditorView } from "../editor/files-editor-host.ts";
import { closeFilesBuffersUnderPath, dirtyFilesBuffersUnderPath } from "../documents/project-files-buffer-lifecycle.ts";
import { setFilesActiveBuffer } from "../documents/project-files-buffers.ts";
import type { FileBuffer } from "../documents/files-buffer-state.ts";
import { type DirtyGuardResult } from "../commands/project-files-lifecycle.ts";
import { type FileBufferKey } from "../components/project-files-model.ts";
import type { FilesScope } from "../components/files-scope.ts";


export type ConfirmTarget =
  | { intent: Exclude<UnsavedChangesIntent, "bulk-close">; key: FileBufferKey }
  | { intent: "bulk-close"; fileNames: string[] };

export type BulkCloseState = {
  keys: FileBufferKey[];
  dirtyKeys: FileBufferKey[];
  /** When set, discard/close also clears every buffer under this deleted path. */
  foreignDelete?: { rootId: string; path: string };
} | null;

type DeleteGuard = {
  rootId: string;
  path: string;
  resolve: (result: DirtyGuardResult) => void;
};

type PendingEditorAction = {
  resolve: (result: "proceed" | "cancel") => void;
  settled: boolean;
};

type ConfirmationDependencies = Pick<FilesScope, "projectId" | "state" | "closeBuffer" | "reloadBuffer" | "setSaveError"> & {
  closeBuffers: (keys: FileBufferKey[], options?: { discardDraft?: boolean }) => boolean;
  discardBuffer: (key: FileBufferKey) => Promise<void>;
  performSave: (key: FileBufferKey) => Promise<boolean>;
  saveable: (buffer: FileBuffer) => boolean;
};

export function createFileConfirmations({ projectId, state, closeBuffer, closeBuffers, reloadBuffer,
  discardBuffer, performSave, saveable, setSaveError }: ConfirmationDependencies) {
  const [confirm, setRawConfirm] = createSignal<ConfirmTarget | null>(null);
  const [bulkClose, setBulkClose] = createSignal<BulkCloseState>(null);
  const [deleteGuard, setRawDeleteGuard] = createSignal<DeleteGuard | null>(null);
  let confirmEpoch = 0;
  let pendingEditorAction: PendingEditorAction | null = null;
  const settleEditorAction = (entry: PendingEditorAction | null, result: "proceed" | "cancel") => {
    if (!entry || entry.settled) return;
    entry.settled = true;
    if (pendingEditorAction === entry) pendingEditorAction = null;
    entry.resolve(result);
  };
  const setConfirm = (next: ConfirmTarget | null) => {
    confirmEpoch++;
    settleEditorAction(pendingEditorAction, "cancel");
    setRawConfirm(next);
  };
  const setDeleteGuard = (next: DeleteGuard | null) => {
    const previous = deleteGuard();
    if (previous && previous !== next) previous.resolve("cancel");
    setRawDeleteGuard(next);
  };
  const ensureCleanDiskForEditorAction = (
    key: FileBufferKey,
  ): Promise<"proceed" | "cancel"> => {
    const buf = state().byKey[key];
    if (!buf?.dirty) return Promise.resolve("proceed");
    return new Promise((resolve) => {
      const entry: PendingEditorAction = { resolve, settled: false };
      setConfirm({ intent: "editor-action", key });
      pendingEditorAction = entry;
    });
  };

  const requestCloseTab = (key: FileBufferKey) => {
    const buf = state().byKey[key];
    if (!buf) return;
    if (buf.dirty) {
      setConfirm({ intent: "close", key });
      return;
    }
    void closeBuffer(key);
  };

  const requestReload = (key: FileBufferKey) => {
    const buf = state().byKey[key];
    if (!buf) return;
    if (buf.dirty) {
      setConfirm({ intent: "reload", key });
      return;
    }
    reloadBuffer(key);
  };

  const requestDiscard = (key: FileBufferKey) => {
    const buf = state().byKey[key];
    if (!buf?.dirty) return;
    setConfirm({ intent: "discard", key });
  };

  const onConfirmDiscard = () => {
    const target = confirm();
    const bulk = bulkClose();
    const capturedGuard = deleteGuard();
    const duringDelete = capturedGuard != null;
    const capturedEditorAction = target?.intent === "editor-action" ? pendingEditorAction : null;
    const discardEpoch = confirmEpoch;
    // Dismiss the dialog for this in-flight discard without treating it as supersession.
    setRawConfirm(null);
    setBulkClose(null);
    if (!target) return;
    // Discarded tabs close before host completion.
    if (target.intent === "bulk-close") {
      if (!bulk || !closeBuffers(bulk.keys, { discardDraft: true })) return;
      if (bulk.foreignDelete) {
        closeFilesBuffersUnderPath(projectId(), bulk.foreignDelete.rootId, bulk.foreignDelete.path);
      }
      return;
    }
    if (target.intent === "close") {
      if (!closeBuffer(target.key, { discardDraft: true })) {
        if (duringDelete) onConfirmCancel();
        return;
      }
      if (capturedGuard && deleteGuard() === capturedGuard) finishDeleteGuardStep();
      return;
    }
    void (async () => {
      await discardBuffer(target.key);
      if (confirmEpoch !== discardEpoch) {
        settleEditorAction(capturedEditorAction, "cancel");
        return;
      }
      if (target.intent === "editor-action") {
        setSaveError(null);
        settleEditorAction(capturedEditorAction, "proceed");
      } else if (target.intent === "discard") {
        setSaveError(null);
        if (capturedGuard) {
          if (deleteGuard() === capturedGuard) finishDeleteGuardStep();
        } else queueMicrotask(() => {
          if (state().activeKey === target.key && document.activeElement === document.body) {
            getFilesEditorView(projectId(), target.key)?.focus();
          }
        });
      } else if (target.intent === "reload") {
        setSaveError(null);
        reloadBuffer(target.key);
      }
    })().catch((err) => {
      settleEditorAction(capturedEditorAction, "cancel");
      if (confirmEpoch === discardEpoch) setSaveError(sourceSaveErrorMessage(err));
    });
  };

  const onConfirmSave = () => {
    const target = confirm();
    if (!target) return;
    if (target.intent === "bulk-close") {
      const bulk = bulkClose();
      if (!bulk) return;
      void (async () => {
        try {
          for (const key of bulk.dirtyKeys) {
            if (confirm() !== target || bulkClose() !== bulk) return;
            setFilesActiveBuffer(projectId(), key);
            const ok = await performSave(key);
            if (confirm() !== target || bulkClose() !== bulk) return;
            if (!ok) {
              setRawConfirm(null);
              setBulkClose(null);
              return;
            }
          }
          if (confirm() !== target || bulkClose() !== bulk) return;
          const keys = bulk.keys;
          const foreign = bulk.foreignDelete;
          setRawConfirm(null);
          setBulkClose(null);
          if (!closeBuffers(keys)) return;
          if (foreign) {
            closeFilesBuffersUnderPath(
              projectId(),
              foreign.rootId,
              foreign.path,
            );
          }
        } catch {
          if (confirm() === target) setRawConfirm(null);
          if (bulkClose() === bulk) setBulkClose(null);
        }
      })();
      return;
    }
    const capturedGuard = deleteGuard();
    const capturedEditorAction = target.intent === "editor-action" ? pendingEditorAction : null;
    const revokeCapturedGuard = () => {
      if (!capturedGuard) return;
      capturedGuard.resolve("cancel");
      if (deleteGuard() === capturedGuard) setRawDeleteGuard(null);
    };
    void performSave(target.key).then(
      async (ok) => {
        const stillCurrent = confirm() === target;
        if (stillCurrent) setRawConfirm(null);
        if (!ok) {
          revokeCapturedGuard();
          settleEditorAction(capturedEditorAction, "cancel");
          return;
        }
        if (capturedGuard) {
          if (deleteGuard() === capturedGuard) finishDeleteGuardStep();
          return;
        }
        if (!stillCurrent) {
          settleEditorAction(capturedEditorAction, "cancel");
          return;
        }
        if (target.intent === "close") {
          void closeBuffer(target.key);
        } else if (target.intent === "editor-action") {
          settleEditorAction(capturedEditorAction, "proceed");
        }
      },
      () => {
        if (confirm() === target) setRawConfirm(null);
        revokeCapturedGuard();
        settleEditorAction(capturedEditorAction, "cancel");
      },
    );
  };

  const confirmBufferSaveable = () => {
    const target = confirm();
    if (!target) return false;
    if (target.intent === "bulk-close") {
      const bulk = bulkClose();
      if (!bulk) return false;
      return bulk.dirtyKeys.some((key) => {
        const buf = state().byKey[key];
        return Boolean(buf && saveable(buf));
      });
    }
    const buf = state().byKey[target.key];
    return Boolean(buf && saveable(buf));
  };

  // Discarding the draft preserves the agent edit in version history.
  const confirmBufferHeldAgentEdit = () => {
    const target = confirm();
    if (!target || target.intent === "bulk-close") return false;
    return state().byKey[target.key]?.heldAgentVersionId != null;
  };

  const nextDeleteGuard = () => {
    const guard = deleteGuard();
    if (!guard) return;
    const first = dirtyFilesBuffersUnderPath(projectId(), guard.rootId, guard.path)[0];
    return { guard, key: first?.key };
  };

  const advanceDeleteGuard = (next: ReturnType<typeof nextDeleteGuard>) => {
    if (!next) return;
    if (!next.key) {
      next.guard.resolve("proceed");
      setRawDeleteGuard(null);
      return;
    }
    setConfirm({ intent: "close", key: next.key });
  };

  const onConfirmCancel = () => {
    const guard = deleteGuard();
    if (guard) {
      guard.resolve("cancel");
      setRawDeleteGuard(null);
    }
    settleEditorAction(pendingEditorAction, "cancel");
    setBulkClose(null);
    setConfirm(null);
  };

  const finishDeleteGuardStep = () => advanceDeleteGuard(nextDeleteGuard());

  const observeDeleteGuard = () => {
    createEffect(nextDeleteGuard, advanceDeleteGuard);
  };
  return { confirm, setConfirm, setBulkClose, deleteGuard, setDeleteGuard, ensureCleanDiskForEditorAction,
    requestCloseTab, requestReload, requestDiscard, onConfirmDiscard, onConfirmSave,
    confirmBufferSaveable, confirmBufferHeldAgentEdit, onConfirmCancel, observeDeleteGuard };
}
