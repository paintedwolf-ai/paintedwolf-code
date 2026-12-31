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

export type OpeningIdentity = {
  documentId: string | null | undefined;
  openingId: number | undefined;
  payloadGeneration: number;
};

/**
 * Tabs this window carries out with native drags, by shell token. A tab stays
 * here until the shell reports that another window accepted it; the shell holds
 * delivery until this window has published the tab's latest draft.
 */
export function createFilesTabTransfers({ projectId, closeBuffer, onFileTabMovedOut }: TransferDependencies) {
  const outgoing = new Map<string, { key: FileBufferKey; originProjectId: string; originOpening: OpeningIdentity }>();
  // A drag can settle before its token reaches this window.
  const settledEarly = new Map<string, FileTabTransferSettled["outcome"]>();
  let disposed = false;

  const isActiveProject = (originProjectId: string) => !disposed && projectId() === originProjectId;

  const captureOpening = (originProjectId: string, key: FileBufferKey): OpeningIdentity | null => {
    const buf = projectFilesState(originProjectId).byKey[key];
    if (!buf) return null;
    return {
      documentId: buf.documentId,
      openingId: buf.openingId,
      payloadGeneration: buf.payloadGeneration,
    };
  };

  const isSameOpening = (
    originProjectId: string,
    key: FileBufferKey,
    expectedOpening?: OpeningIdentity | null,
  ): boolean => {
    if (!isActiveProject(originProjectId)) return false;
    if (!expectedOpening) return true;
    const buf = projectFilesState(originProjectId).byKey[key];
    if (!buf) return false;
    if (expectedOpening.openingId !== undefined || buf.openingId !== undefined) {
      if (buf.openingId !== expectedOpening.openingId) return false;
      if (
        expectedOpening.documentId != null &&
        buf.documentId != null &&
        buf.documentId !== expectedOpening.documentId
      ) {
        return false;
      }
      return true;
    }
    return (
      buf.documentId === expectedOpening.documentId &&
      buf.payloadGeneration === expectedOpening.payloadGeneration
    );
  };

  const releaseCommittedSource = async (
    key: FileBufferKey,
    expectedProjectId?: string,
    expectedOpening?: OpeningIdentity,
  ) => {
    const originProjectId = expectedProjectId ?? projectId();
    if (!isSameOpening(originProjectId, key, expectedOpening)) return;
    const released = closeBuffer(key);
    if (!released) return;
    const outcome = await released;
    // Only a clean release completes the transfer; restored or superseded (reopened) tabs must not notify moved-out.
    if (outcome !== "released" || !isActiveProject(originProjectId)) return;
    scheduleSessionFidelityPersist();
    await onFileTabMovedOut()?.(key);
  };

  const settle = ({ token, outcome }: FileTabTransferSettled) => {
    if (disposed) return;
    const entry = outgoing.get(token);
    if (!entry) {
      settledEarly.set(token, outcome);
      return;
    }
    outgoing.delete(token);
    if (outcome === "committed") {
      void releaseCommittedSource(entry.key, entry.originProjectId, entry.originOpening)
        .catch((err) => console.debug("[item-window] release transferred tab failed", err));
    }
  };

  const publishDraft = async (
    key: FileBufferKey,
    expectedProjectId?: string,
    expectedOpening?: OpeningIdentity,
  ) => {
    const originProjectId = expectedProjectId ?? projectId();
    if (!isSameOpening(originProjectId, key, expectedOpening)) {
      throw new Error("The dragged file tab was superseded before handoff.");
    }
    flushFilesDraftSyncFor(originProjectId, key);
    const buffer = projectFilesState(originProjectId).byKey[key];
    if (!buffer) throw new Error("The dragged file tab is no longer open.");
    if (buffer.dirty && !(await publishEditorDocumentDraft(originProjectId, buffer))) {
      throw new Error("The latest file draft could not be handed off.");
    }
    if (!isSameOpening(originProjectId, key, expectedOpening)) {
      throw new Error("The dragged file tab was superseded before handoff.");
    }
  };

  const handOff = async (
    token: string,
    key: FileBufferKey,
    originProjectId: string,
    originOpening: OpeningIdentity,
  ) => {
    try {
      await publishDraft(key, originProjectId, originOpening);
      if (!isSameOpening(originProjectId, key, originOpening)) {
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
    const originOpening = captureOpening(originProjectId, key);
    if (!originOpening) return;
    void transfer(key).then(
      (token) => {
        if (!isSameOpening(originProjectId, key, originOpening)) {
          void abandonFileTabTransfer(token).catch((err) => console.debug("[item-window] abandon tab transfer failed", err));
          return;
        }
        outgoing.set(token, { key, originProjectId, originOpening });
        const early = settledEarly.get(token);
        if (early) {
          settledEarly.delete(token);
          settle({ token, outcome: early });
          return;
        }
        void handOff(token, key, originProjectId, originOpening);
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

  return {
    start,
    observe: () => listenFileTabTransfer(settle),
    captureOpening,
    isSameOpening,
    publishDraft,
    releaseCommittedSource,
    dispose,
  };
}
