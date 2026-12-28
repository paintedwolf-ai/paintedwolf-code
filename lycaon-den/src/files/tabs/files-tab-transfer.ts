import { abandonFileTabTransfer, listenFileTabTransfer, readyFileTabTransfer, type FileTabTransferSettled } from "../../platform/windows/item-windows.ts";
import { publishEditorDocumentDraft } from "../documents/editor-document.ts";
import { flushFilesDraftSyncFor } from "../documents/files-draft-sync.ts";
import { projectFilesState } from "../documents/files-buffer-state.ts";
import { scheduleSessionFidelityPersist } from "../editor/editor-session-fidelity.ts";
import { type FileBufferKey } from "../components/project-files-model.ts";
import type { FilesScope } from "../components/files-scope.ts";

type TransferDependencies = Pick<FilesScope, "projectId" | "closeBuffer"> & {
  onFileTabMovedOut: () => ((key: FileBufferKey) => void | Promise<void>) | undefined;
};

/**
 * Tabs this window carries out with native drags, by shell token. A tab stays
 * here until the shell reports that another window owns it; the shell holds
 * delivery until this window has published the tab's latest draft.
 */
export function createFilesTabTransfers({ projectId, closeBuffer, onFileTabMovedOut }: TransferDependencies) {
  const outgoing = new Map<string, { key: FileBufferKey; originProjectId: string }>();
  // A drag can settle before its token reaches this window.
  const settledEarly = new Map<string, FileTabTransferSettled["outcome"]>();
  let disposed = false;

  const isOwnedProject = (originProjectId: string) => !disposed && projectId() === originProjectId;

  const releaseCommittedSource = async (key: FileBufferKey, expectedProjectId?: string) => {
    const originProjectId = expectedProjectId ?? projectId();
    if (!isOwnedProject(originProjectId)) return;
    const released = closeBuffer(key);
    if (!released) return;
    const outcome = await released;
    // Only a clean release transfers ownership; restored or superseded (reopened) tabs must not notify moved-out.
    if (outcome !== "released" || !isOwnedProject(originProjectId)) return;
    scheduleSessionFidelityPersist();
    void onFileTabMovedOut()?.(key);
  };

  const settle = ({ token, outcome }: FileTabTransferSettled) => {
    if (disposed) return;
    const entry = outgoing.get(token);
    if (!entry) {
      settledEarly.set(token, outcome);
      return;
    }
    outgoing.delete(token);
    if (outcome === "committed") void releaseCommittedSource(entry.key, entry.originProjectId);
  };

  const publishDraft = async (key: FileBufferKey, expectedProjectId?: string) => {
    const originProjectId = expectedProjectId ?? projectId();
    if (!isOwnedProject(originProjectId)) {
      throw new Error("The dragged file tab belongs to a previous project.");
    }
    flushFilesDraftSyncFor(originProjectId, key);
    const buffer = projectFilesState(originProjectId).byKey[key];
    if (!buffer) throw new Error("The dragged file tab is no longer open.");
    if (buffer.dirty && !(await publishEditorDocumentDraft(originProjectId, buffer))) {
      throw new Error("The latest file draft could not be handed off.");
    }
    if (!isOwnedProject(originProjectId)) {
      throw new Error("The dragged file tab was superseded before handoff.");
    }
  };

  const handOff = async (token: string, key: FileBufferKey, originProjectId: string) => {
    try {
      await publishDraft(key, originProjectId);
      if (!isOwnedProject(originProjectId)) {
        throw new Error("The dragged file tab was superseded before handoff.");
      }
      await readyFileTabTransfer(token);
    } catch (err) {
      console.debug("[item-window] native tab transfer abandoned", err);
      await abandonFileTabTransfer(token).catch((abandonErr) => console.debug("[item-window] abandon tab transfer failed", abandonErr));
    }
  };

  /** Starts the native drag while the pointer button is still held. */
  const start = (transfer: (bufferKey: string) => Promise<string>, key: FileBufferKey) => {
    const originProjectId = projectId();
    void transfer(key).then(
      (token) => {
        if (!isOwnedProject(originProjectId)) {
          void abandonFileTabTransfer(token).catch((err) => console.debug("[item-window] abandon tab transfer failed", err));
          return;
        }
        outgoing.set(token, { key, originProjectId });
        const early = settledEarly.get(token);
        if (early) {
          settledEarly.delete(token);
          settle({ token, outcome: early });
          return;
        }
        void handOff(token, key, originProjectId);
      },
      (err) => console.debug("[item-window] native tab drag failed to start", err),
    );
  };

  const dispose = () => {
    disposed = true;
    for (const token of outgoing.keys()) {
      void abandonFileTabTransfer(token).catch((err) => console.debug("[item-window] abandon tab transfer failed", err));
    }
    outgoing.clear();
    settledEarly.clear();
  };

  return { start, observe: () => listenFileTabTransfer(settle), publishDraft, releaseCommittedSource, dispose };
}
