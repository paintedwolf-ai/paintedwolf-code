import { isComposedBufferKind, isWorkerFileBuffer } from "./project-files-buffer-kind.ts";
import { createSignal } from "solid-js";
import { dropRefusedPicks, isPickRefusal } from "../../components/git/git-worktree-inspection.ts";
import { canEditLoadedSource, sourceSaveErrorMessage } from "../../components/source/editor/source-editor-model.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { SourceEncoding } from "../../api/types.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { discardEditorDocument, editorReplica, publishEditorDocumentDraft } from "./editor-document.ts";
import { recordInventoryOpen } from "../tree/file-inventory.ts";
import { LatestOperation } from "../../shared/latest-operation.ts";
import { flushFilesDraftSyncFor } from "./files-draft-sync.ts";
import { filesBufferText, type FileBuffer } from "./files-buffer-state.ts";
import {
  activeProjectWorktreeIds,
  bufferCheckoutWorktreeId,
  checkoutWriteTargetFor,
  UNKNOWN_CHECKOUT_WRITE_ERROR,
  workspaceRootCheckout,
} from "../source/files-checkout-scope.ts";
import { isOutsideRoot } from "../source/outside-namespace.ts";
import { saveProjectFileDocument } from "./project-file-document-save.ts";
import { applyFilesBufferEditorDocument, discardFilesBufferDraft, markFilesBufferLoading, setFilesBufferEol } from "./project-files-buffer-io.ts";
import { closeFilesBuffer, openFilesBuffer } from "./project-files-buffer-lifecycle.ts";
import { setFilesActiveBuffer } from "./project-files-buffers.ts";
import type { EolKind } from "../../components/source/editor/eol.ts";
import { pushProjectJump } from "../components/project-files-jump-bridge.ts";
import { type FileBufferKey } from "../components/project-files-model.ts";
import { dropFilesEditorHandlers } from "../editor/files-editor-host.ts";
import type { FilesScope } from "../components/files-scope.ts";

export function createFileDocumentCommands({ projectId, client, sourceSessionId, state, versionForBuffer,
  refreshScopeMarks, setSaveError }: Pick<FilesScope, "projectId" | "client" | "sourceSessionId" | "state" |
  "versionForBuffer" | "refreshScopeMarks" | "setSaveError">) {
  let savedFlashTimer: ReturnType<typeof setTimeout> | undefined;
  const [saving, setSaving] = createSignal(false);
  const [changingEditorState, setChangingEditorState] = createSignal(false);
  const editorStateChanges = new LatestOperation();
  const beginEditorStateChange = () => {
    const token = editorStateChanges.begin();
    setChangingEditorState(true);
    return {
      isCurrent: () => token.isCurrent(),
      finish: () => {
        if (!token.finish()) return;
        setChangingEditorState(false);
      },
    };
  };
  const resetEditorStateChange = () => {
    editorStateChanges.invalidate();
    setChangingEditorState(false);
  };
  const [savedFlash, setSavedFlash] = createSignal(false);
  const sourceEditable = (buf: FileBuffer) =>
    !isWorkerFileBuffer(buf) &&
    canEditLoadedSource({
      kind: buf.kind,
      overLimit: buf.overLimit,
      sha256: buf.baseSha256,
      encoding: buf.encoding,
      jobId: buf.jobId,
      workspaceKey: buf.workspaceKey,
      writable: buf.writable,
    });
  const editable = (buf: FileBuffer) =>
    !isWorkerFileBuffer(buf) &&
    versionForBuffer(buf) == null &&
    !buf.loading && !buf.loadError && !buf.editorResolving && !buf.editorEditingBlock &&
    !buf.editorOpening &&
    (Boolean(buf.checkoutUnavailable && buf.documentId) || sourceEditable(buf)) &&
    editorReplica(buf.documentId) != null;
  const saveable = (buf: FileBuffer) =>
    !isWorkerFileBuffer(buf) &&
    versionForBuffer(buf) == null &&
    !buf.checkoutUnavailable &&
    sourceEditable(buf) &&
    !!buf.documentId &&
    !buf.diverged;
  const performSave = async (key: FileBufferKey): Promise<boolean> => {
    flushFilesDraftSyncFor(projectId(), key);
    const buf = state().byKey[key];
    const c = client();
    if (!buf || !c || !buf.dirty || buf.diverged || saving()) return false;
    if (!saveable(buf)) return false;
    setSaving(true);
    setSaveError(null);
    const result = await saveProjectFileDocument({
      client: c,
      projectId: projectId(),
      key,
      sessionId: sourceSessionId(),
    });
    setSaving(false);
    if (result.status === "saved") {
      void refreshScopeMarks();
      setSavedFlash(true);
      if (savedFlashTimer) clearTimeout(savedFlashTimer);
      savedFlashTimer = setTimeout(() => setSavedFlash(false), 1600);
      return true;
    }
    if (result.status === "clean") return true;
    setSaveError(result.message);
    return false;
  };

  const discardBuffer = async (key: FileBufferKey) => {
    const buffer = state().byKey[key];
    if (buffer?.documentId) {
      const document = await discardEditorDocument(projectId(), buffer);
      if (document) applyFilesBufferEditorDocument(projectId(), key, document);
      return;
    }
    discardFilesBufferDraft(projectId(), key);
  };
  const reloadBuffer = (key: FileBufferKey) => {
    dropFilesEditorHandlers(projectId(), key);
    markFilesBufferLoading(projectId(), key);
  };

  const openCurrentProjectFile = (buffer: FileBuffer) => {
    const rootMeta = workspaceRootCheckout(projectId(), buffer.rootId);
    const matchesLiveCheckout = (candidate: FileBuffer) => {
      if (candidate.checkoutUnavailable) return false;
      if (rootMeta) {
        if (candidate.branchId !== undefined) return candidate.branchId === rootMeta.branchId;
        if (candidate.worktreeId !== undefined) return candidate.worktreeId === rootMeta.worktreeId;
        return rootMeta.branchId === "";
      }
      return !candidate.worktreeId && (!candidate.branchId || candidate.branchId === "");
    };
    const current = state().order
      .map((key) => state().byKey[key])
      .find((candidate) =>
        candidate != null &&
        !candidate.source &&
        !isWorkerFileBuffer(candidate) &&
        !isComposedBufferKind(candidate.kind) &&
        !candidate.diffPreview &&
        matchesLiveCheckout(candidate) &&
        candidate.rootId === buffer.rootId &&
        candidate.path === buffer.path
      );
    if (current) {
      setFilesActiveBuffer(projectId(), current.key);
      return;
    }
    const key = openFilesBuffer(projectId(), {
      rootId: buffer.rootId,
      rootLabel: buffer.rootLabel,
      path: buffer.path,
      ...(rootMeta
        ? {
            branchId: rootMeta.branchId,
            ...(rootMeta.worktreeId ? { worktreeId: rootMeta.worktreeId } : {}),
          }
        : {}),
      intent: "permanent",
    });
    recordInventoryOpen(projectId(), buffer);
    pushProjectJump(projectId(), {
      bufferKey: key,
      rootId: buffer.rootId,
      path: buffer.path,
      line: 1,
    });
  };

  const makeBufferEditable = (buffer: FileBuffer) => {
    const c = client();
    if (!c || isWorkerFileBuffer(buffer) || isOutsideRoot(projectId(), buffer.rootId) || !buffer.baseSha256 || !buffer.rootId) return;
    const change = beginEditorStateChange();
    setSaveError(null);
    const worktreeId = bufferCheckoutWorktreeId(projectId(), buffer, activeProjectWorktreeIds(projectId()));
    const target = checkoutWriteTargetFor(projectId(), buffer.rootId, worktreeId);
    if (!target) {
      setSaveError(UNKNOWN_CHECKOUT_WRITE_ERROR);
      change.finish();
      return;
    }
    void c.makeProjectSourceEditable(
      projectId(),
      {
        path: buffer.path,
        root_id: buffer.rootId,
        base_sha256: buffer.baseSha256,
      },
      sourceSessionId(),
      target,
    ).then(
      () => reloadBuffer(buffer.key),
      (err) => {
        if (change.isCurrent()) setSaveError(sourceSaveErrorMessage(err));
      },
    ).finally(change.finish);
  };

  /** Line endings belong to an editable working document; other tabs have none to change. */
  const chooseLineEndings = (buf: FileBuffer, eol: EolKind) => {
    if (!editable(buf)) return;
    setFilesBufferEol(projectId(), buf.key, eol);
    const next = state().byKey[buf.key];
    if (next) void publishEditorDocumentDraft(projectId(), next);
  };
  const toggleLineEndings = (buf: FileBuffer) => chooseLineEndings(buf, buf.eol === "crlf" ? "lf" : "crlf");

  /** Saves an unavailable checkout's retained draft into the currently inspected live checkout. */
  const saveToActiveCheckout = async (
    key: FileBufferKey,
    destination?: { rootId?: string; path?: string; worktreeId?: string },
  ): Promise<FileBufferKey | null> => {
    const originProjectId = projectId();
    const originSessionId = sourceSessionId();
    const originClient = client();
    flushFilesDraftSyncFor(originProjectId, key);
    const buf = state().byKey[key];
    if (!buf || !originClient || saving()) return null;
    const originDocId = buf.documentId;
    const originEditRevision = buf.editRevision;
    const originPayloadGen = buf.payloadGeneration;
    const targetRootId = destination?.rootId?.trim() || buf.rootId;
    const targetPath = destination?.path?.trim() || buf.path;
    const explicitDestinationWorktree = destination?.worktreeId?.trim() || undefined;
    const resolveLiveDestination = () => {
      const rootCheckout = state().rootCheckouts[targetRootId];
      if (rootCheckout) {
        return {
          worktreeId: rootCheckout.branchId === "" ? undefined : rootCheckout.worktreeId?.trim() || undefined,
          branchId: rootCheckout.branchId,
        };
      }
      const picked = activeProjectWorktreeIds(originProjectId);
      return {
        worktreeId: picked && picked.length === 1 ? picked[0]?.trim() || undefined : undefined,
        branchId: undefined as string | undefined,
      };
    };
    const initialLiveDestination = explicitDestinationWorktree ? undefined : resolveLiveDestination();
    const targetWorktreeId = explicitDestinationWorktree ?? initialLiveDestination?.worktreeId;
    const targetBranchId = targetWorktreeId ? undefined : initialLiveDestination?.branchId;
    const writeTarget = targetWorktreeId
      ? { worktreeId: targetWorktreeId }
      : targetBranchId === ""
        ? { checkoutTarget: "project" as const }
        : null;
    if (!writeTarget) {
      setSaveError(UNKNOWN_CHECKOUT_WRITE_ERROR);
      return null;
    }
    const text = filesBufferText(buf);
    const isOriginContext = () =>
      projectId() === originProjectId &&
      sourceSessionId() === originSessionId &&
      client() === originClient;
    const isSameDestination = () => {
      if (explicitDestinationWorktree) return true;
      const live = resolveLiveDestination();
      return (
        live.worktreeId === initialLiveDestination?.worktreeId &&
        live.branchId === initialLiveDestination?.branchId
      );
    };
    const isSameOpening = () => {
      if (!isOriginContext() || !isSameDestination()) return false;
      const current = state().byKey[key];
      return (
        current != null &&
        current.documentId === originDocId &&
        current.payloadGeneration === originPayloadGen &&
        current.editRevision === originEditRevision
      );
    };
    setSaving(true);
    setSaveError(null);
    try {
      let baseSha256 = "";
      let existingEncoding: SourceEncoding | undefined;
      try {
        const existing = await originClient.getProjectSource(originProjectId, targetPath, {
          rootId: targetRootId,
          sessionId: originSessionId,
          ...(targetWorktreeId ? { worktreeId: targetWorktreeId } : { checkoutTarget: "project" as const }),
        });
        baseSha256 = existing.sha256 ?? "";
        existingEncoding = existing.encoding;
      } catch (readErr) {
        if (readErr instanceof LycaonApiError && readErr.code === API_ERROR_CODE.SOURCE_NOT_FOUND) {
          if (!isSameOpening()) return null;
          const createReq = { operation_id: crypto.randomUUID(), path: targetPath, kind: "file" as const, root_id: targetRootId };
          await originClient.createProjectSourceEntry(
            originProjectId,
            createReq,
            originSessionId,
            writeTarget,
          );
          baseSha256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";
        } else {
          throw readErr;
        }
      }
      if (!isSameOpening()) return null;
      const encoding: SourceEncoding | undefined = buf.encoding ?? existingEncoding;
      if (!encoding) {
        if (isOriginContext()) setSaveError("Could not determine the file encoding.");
        return null;
      }
      const req = {
        operation_id: crypto.randomUUID(),
        root_id: targetRootId,
        path: targetPath,
        content: text,
        encoding,
        base_sha256: baseSha256,
      };
      const written = await originClient.replaceProjectSource(
        originProjectId,
        req,
        originSessionId,
        writeTarget,
      );
      // Preserve the committed write; avoid stale UI updates if context or implicit destination changed in flight.
      if (!isOriginContext() || !isSameDestination()) return null;
      void refreshScopeMarks();
      const nextKey = openFilesBuffer(originProjectId, {
        rootId: targetRootId,
        rootLabel: buf.rootLabel,
        path: written.path || targetPath,
        intent: "permanent",
        ...(targetWorktreeId ? { worktreeId: targetWorktreeId } : { branchId: targetBranchId }),
      });
      if (nextKey !== key && isSameOpening()) {
        void closeFilesBuffer(originProjectId, key, { discardDraft: true });
      }
      return nextKey;
    } catch (error) {
      if (isOriginContext()) {
        setSaveError(sourceSaveErrorMessage(error));
        // A save is a write: refused picks are dropped and the person saves again.
        if (isPickRefusal(error)) void dropRefusedPicks({ projectId: originProjectId, worktreeIds: targetWorktreeId });
      }
      return null;
    } finally {
      setSaving(false);
    }
  };

  const clearSavedFlashTimer = () => { if (savedFlashTimer) clearTimeout(savedFlashTimer); };
  return {
    saving,
    setSaving,
    savedFlash,
    setSavedFlash,
    changingEditorState,
    resetEditorStateChange,
    editable,
    saveable,
    performSave,
    saveToActiveCheckout,
    discardBuffer,
    reloadBuffer,
    openCurrentProjectFile,
    makeBufferEditable,
    chooseLineEndings,
    toggleLineEndings,
    clearSavedFlashTimer,
  };
}
