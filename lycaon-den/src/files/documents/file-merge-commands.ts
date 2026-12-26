import { outsideFileId } from "../source/outside-namespace.ts";
import { activeProjectWorktreeIds, bufferCheckoutWorktreeId } from "../source/files-checkout-scope.ts";
import { WORKER_WORKSPACE_UNAVAILABLE } from "../source/worker-workspace-unavailable.ts";
import { filesBufferText, type FileBuffer } from "../documents/files-buffer-state.ts";
import { createSignal } from "solid-js";
import { normalizeEolForEditor } from "../../components/source/editor/eol.ts";
import { isSourceWriteConflict, sourceSaveErrorMessage } from "../../components/source/editor/source-editor-model.ts";
import type { BufferMergeApplyPayload, BufferMergeModel } from "../documents/buffer-merge.ts";
import { saveDraftToCheckout, type CheckoutDestination } from "../documents/checkout-draft-save.ts";
import { resolveEditorConflict, editorReplica } from "../documents/editor-document.ts";
import { flushFilesDraftSyncFor } from "../documents/files-draft-sync.ts";
import { applyFilesBufferEditorDocument, clearFilesBufferCloseError } from "../documents/project-files-buffer-io.ts";
import { type FileBufferKey } from "../components/project-files-model.ts";
import { dropFilesEditorHandlers } from "../editor/files-editor-host.ts";
import type { FilesScope } from "../components/files-scope.ts";

export function createFileMergeCommands({ projectId, client, sourceSessionId, state, refreshScopeMarks,
  setSaveError }: Pick<FilesScope, "projectId" | "client" | "sourceSessionId" | "state" | "refreshScopeMarks" | "setSaveError">) {
  const [mergeModel, setMergeModel] = createSignal<BufferMergeModel | null>(
    null,
  );
  const [mergeNote, setMergeNote] = createSignal<string | null>(null);
  const [mergeApplying, setMergeApplying] = createSignal(false);
  /** The version the merge is against: at the destination, or at the buffer's own address. */
  const readTheirs = async (buf: FileBuffer, destination?: CheckoutDestination) => {
    if (buf.jobId && !buf.workspaceKey) throw new Error(WORKER_WORKSPACE_UNAVAILABLE);
    const worktreeId = destination
      ? destination.worktreeId
      : buf.workspaceKey ? undefined : bufferCheckoutWorktreeId(projectId(), buf, activeProjectWorktreeIds(projectId()));
    const res = await client()!.getProjectSource(projectId(), destination?.path ?? buf.path, {
      ...(!destination && buf.workspaceKey ? { workspaceKey: buf.workspaceKey, ...(buf.incarnation ? { expectedIncarnation: buf.incarnation } : {}) } : {}),
      ...(worktreeId ? { worktreeId } : {}),
      rootId: destination?.rootId ?? (buf.rootId || undefined),
      fileId: destination ? undefined : outsideFileId(projectId(), buf),
      sessionId: sourceSessionId(),
    });
    if (destination && !res.encoding) throw new Error("The file there is not text.");
    return {
      text: normalizeEolForEditor(res.content).text,
      sha256: res.sha256?.trim() || "",
      destination: destination && res.encoding ? { ...destination, encoding: res.encoding } : undefined,
    };
  };
  const openMergeForBuffer = async (key: FileBufferKey, destination?: CheckoutDestination) => {
    flushFilesDraftSyncFor(projectId(), key);
    const buf = state().byKey[key];
    const c = client();
    if (!buf || !c) return;
    try {
      const replica = editorReplica(buf.documentId);
      await replica?.flush();
      await editorReplica(buf.documentId)?.synchronize();
      const reviewedRevision = editorReplica(buf.documentId)?.accepted.revision;
      if (reviewedRevision == null) throw new Error("The editor document is unavailable.");
      const theirs = await readTheirs(buf, destination);
      setMergeNote(null);
      setMergeModel({
        bufferKey: key,
        mine: editorReplica(buf.documentId)?.text.toString() ?? filesBufferText(buf),
        theirs: theirs.text,
        comparison: "disk",
        theirsSha256: theirs.sha256,
        documentRevision: reviewedRevision,
        destination: theirs.destination,
      });
    } catch {
      setSaveError("Could not load the on-disk version for merge.");
    }
  };

  /** Shows the merge again, against whichever side moved since it was reviewed. */
  const reviewAgain = async (buf: FileBuffer, payload: BufferMergeApplyPayload) => {
    const theirs = await readTheirs(buf, payload.destination);
    const replica = editorReplica(buf.documentId);
    await replica?.synchronize();
    const current = replica?.accepted;
    if (!current || !replica) throw new Error("The editor document is unavailable.");
    const documentMoved = current.revision !== payload.documentRevision;
    setMergeModel({
      bufferKey: payload.bufferKey,
      mine: documentMoved ? replica.acceptedText : payload.content,
      theirs: documentMoved ? payload.content : theirs.text,
      comparison: documentMoved ? "retained" : "disk",
      theirsSha256: theirs.sha256,
      documentRevision: current.revision,
      destination: theirs.destination,
    });
    setMergeNote(documentMoved
      ? "The document changed again. Review current edits against your retained merge."
      : "Disk changed again. Review the updated merge.");
  };

  const applyMerge = async (payload: BufferMergeApplyPayload) => {
    const c = client();
    const key = payload.bufferKey;
    const buf = state().byKey[key];
    if (!c || !buf?.encoding || !buf.documentId || buf.documentRevision == null) {
      setSaveError("The file moved or closed before the merge was applied.");
      return;
    }
    flushFilesDraftSyncFor(projectId(), key);
    setMergeApplying(true);
    setMergeNote(null);
    try {
      if (payload.destination) {
        const replica = editorReplica(buf.documentId);
        await replica?.flush();
        await replica?.synchronize();
        if (replica?.accepted.revision !== payload.documentRevision) {
          await reviewAgain(buf, payload);
          return;
        }
        const { encoding, ...destination } = payload.destination;
        await saveDraftToCheckout({
          client: c, projectId: projectId(), sessionId: sourceSessionId(), key, destination,
          draft: { text: payload.content, eol: buf.eol, encoding, baseSha256: payload.baseSha256 },
        });
      } else {
        const document = await resolveEditorConflict(projectId(), buf, payload.content, payload.baseSha256, payload.documentRevision);
        if (document) applyFilesBufferEditorDocument(projectId(), key, document);
        clearFilesBufferCloseError(projectId(), key);
      }
      void refreshScopeMarks();
      setMergeModel(null);
      dropFilesEditorHandlers(projectId(), key);
    } catch (err: unknown) {
      if (isSourceWriteConflict(err)) await reviewAgain(buf, payload);
      else setSaveError(sourceSaveErrorMessage(err));
    } finally {
      setMergeApplying(false);
    }
  };

  return { mergeModel, setMergeModel, mergeNote, setMergeNote, mergeApplying, openMergeForBuffer, applyMerge };
}
