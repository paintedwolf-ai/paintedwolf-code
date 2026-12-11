import { workerFileScope, isWorkerFileBuffer } from "./project-files-buffer-kind.ts";
import { outsideFileId } from "../source/outside-namespace.ts";
import { recoverPickRefusal } from "../../components/git/git-worktree-inspection.ts";
import { activeProjectWorktreeIds, bufferCheckoutWorktreeId } from "../source/files-checkout-scope.ts";
import { retainFileDocument } from "../documents/files-residency.ts";
import { DocumentCapacityError, type DocumentReservation } from "../documents/document-residency.ts";
import { onCleanup } from "solid-js";
import { LycaonApiError } from "../../api/http.ts";
import { BackendTransportError } from "../../platform/connection/request-connectivity.ts";
import { loadFormatSettingsForBuffer } from "../../components/source/editor/format-settings-load.ts";
import { sourceSaveErrorMessage } from "../../components/source/editor/source-editor-model.ts";
import { evictEditorDocument } from "../documents/editor-document.ts";
import { flushFilesDraftSyncFor } from "../documents/files-draft-sync.ts";
import { scheduleFilesHotExitPersist } from "../documents/files-hot-exit.ts";
import { presentOpenedDocument, receiveOpenedEditorDocument, releaseUnclaimedEditorDocument } from "../documents/editor-document.ts";
import { openFileBufferSource } from "../source/files-source-read.ts";
import { WORKER_WORKSPACE_UNAVAILABLE } from "../source/worker-workspace-unavailable.ts";
import { setSelectedFileVersion } from "../history/files-version-selection.ts";
import { isComposedBufferKind } from "../documents/project-files-buffer-kind.ts";
import { fileBufferKey } from "../components/project-files-model.ts";
import { applyFilesBufferEditorDocument, applyFilesBufferLoad, applyFilesBufferLoadError, setFilesBufferCapacityError, finishFilesBufferLoad, markFilesBufferLoading } from "../documents/project-files-buffer-io.ts";
import { closeFilesBuffer } from "../documents/project-files-buffer-lifecycle.ts";
import { filesBufferNeedsBody, projectFilesState, type FileBuffer } from "../documents/files-buffer-state.ts";
import { applyProjectSourceLoadFailure } from "../components/project-files-load-error.ts";
import { setProjectFilesRevealRequest } from "../tree/project-files-reveal.ts";
import {
  bufferRequestIdentity,
  sharedBufferLoadRequests as bufferLoadRequests,
  sharedBufferReadGenerations,
} from "./files-buffer-request-tracking.ts";
import type { FilesScope } from "../components/files-scope.ts";

/** Transport failures reopen a file this many times before its read reports the failure. */
const TRANSPORT_RETRY_LIMIT = 4;

type BufferLoadingDependencies = Pick<FilesScope, "projectId" | "client" | "sourceSessionId" | "live" |
  "filesWorkspaceId" | "dropFileVersionState" | "loadVersionHistory" | "setSaveError"> & {
  refreshProjectWorkspace: (workspaceId: string) => boolean;
};

export function createBufferLoading({ projectId, client, sourceSessionId, dropFileVersionState,
  loadVersionHistory, setSaveError, live, filesWorkspaceId,
  refreshProjectWorkspace }: BufferLoadingDependencies) {
  const retries = new Set<ReturnType<typeof setTimeout>>();
  onCleanup(() => { for (const retry of retries) clearTimeout(retry); retries.clear(); });
  const loadBuffer = (buf: FileBuffer, transportFailures = 0) => {
    if (isComposedBufferKind(buf.kind)) return;
    const c = client();
    if (!c) {
      applyFilesBufferLoadError(
        projectId(),
        buf.key,
        "Sidecar is not connected.",
      );
      return;
    }
    const bufferKey = buf.key;
    const editRevision = buf.editRevision;
    const scope = workerFileScope(buf);
    const requestKey = bufferRequestIdentity(projectId(), buf);
    let settledKey = bufferKey;
    const loadToken = bufferLoadRequests.begin(requestKey, buf);
    if (loadToken == null) return;
    const readGeneration = sharedBufferReadGenerations.begin(requestKey);
    const isCurrent = () => {
      const current = projectFilesState(projectId()).byKey[settledKey];
      return (
        bufferLoadRequests.isCurrent(requestKey, loadToken) &&
        sharedBufferReadGenerations.isCurrent(requestKey, readGeneration) &&
        current != null &&
        current.path === buf.path &&
        current.rootId === buf.rootId &&
        workerFileScope(current) === scope
      );
    };
    void (async () => {
      let sourceLoaded = false;
      let reservation: DocumentReservation | undefined;
      let adoption: ReturnType<typeof receiveOpenedEditorDocument> | undefined;
      try {
        const selected = projectFilesState(projectId()).pendingKey ?? projectFilesState(projectId()).activeKey;
        const wanted = () => {
          if (!live() || !isCurrent()) return false;
          const state = projectFilesState(projectId());
          const aimed = state.pendingKey ?? state.activeKey;
          if (aimed === buf.key) return true;
          const index = aimed ? state.order.indexOf(aimed) : -1;
          return state.order[index - 1] === buf.key || state.order[index + 1] === buf.key;
        };
        const opened = await openFileBufferSource(c, projectId(), buf, sourceSessionId(), selected === buf.key ? "foreground" : "background", wanted);
        reservation = opened.reservation;
        const res = opened.source;
        const releaseOpened = () => { if (opened.document) void releaseUnclaimedEditorDocument(projectId(), opened.document).catch(() => undefined); };
        if (!isCurrent()) { releaseOpened(); return; }
        const isWorker = isWorkerFileBuffer(buf);
        const expectedKind = isWorker ? "worker" : "project";
        if (res.workspace_kind !== expectedKind) {
          releaseOpened();
          throw new Error("Source read returned the wrong workspace kind.");
        }
        const linkedCheckout = Boolean(buf.worktreeId || (buf.branchId && buf.branchId !== ""));
        if (!isWorker && !linkedCheckout && res.workspace_id !== filesWorkspaceId()) {
          refreshProjectWorkspace(res.workspace_id);
          releaseOpened();
          return;
        }
        flushFilesDraftSyncFor(projectId(), bufferKey);
        const beforeLoad = projectFilesState(projectId()).byKey[bufferKey];
        // A cold tab's dirty flag mirrors host-held edits; only local text can be overwritten.
        if (!beforeLoad || (beforeLoad.dirty && !filesBufferNeedsBody(beforeLoad)) || beforeLoad.editRevision !== editRevision) {
          finishFilesBufferLoad(projectId(), bufferKey);
          releaseOpened();
          return;
        }
        const presented = presentOpenedDocument(opened.document, opened.retained);
        adoption = opened.document ? receiveOpenedEditorDocument(projectId(), c, opened.document, presented?.confirmed, reservation, opened.offline) : undefined;
        const previousDocumentId = beforeLoad.documentId;
        const stableFileId = res.file_id?.trim() ?? "";
        const targetKey = stableFileId
          ? fileBufferKey(beforeLoad.rootId, res.path, beforeLoad.jobId, stableFileId)
          : bufferKey;
        const mergedIntoExisting = targetKey !== bufferKey && Boolean(projectFilesState(projectId()).byKey[targetKey]);
        settledKey = applyFilesBufferLoad(projectId(), bufferKey, res, presented?.loaded);
        // Merging a duplicate provisional load must not wipe a historical version already selected on the existing tab.
        if (settledKey !== bufferKey && !mergedIntoExisting) setSelectedFileVersion(projectId(), settledKey, null);
        sourceLoaded = true;
        const painted = projectFilesState(projectId()).byKey[settledKey];
        if (reservation && painted) retainFileDocument(projectId(), painted, reservation);
        const accepted = await adoption;
        if (accepted && isCurrent()) applyFilesBufferEditorDocument(projectId(), settledKey, accepted);
        const updated = projectFilesState(projectId()).byKey[settledKey];
        if (!updated) {
          scheduleFilesHotExitPersist(projectId());
          return;
        }
        if (reservation) retainFileDocument(projectId(), updated, reservation);
        if (updated.deleted) {
          if (previousDocumentId) {
            void evictEditorDocument(previousDocumentId).catch((error) => setSaveError(sourceSaveErrorMessage(error)));
          }
          dropFileVersionState(settledKey);
          loadVersionHistory(updated);
          scheduleFilesHotExitPersist(projectId());
          return;
        }
        if (!isCurrent()) return;
        const forConfig = projectFilesState(projectId()).byKey[settledKey];
        if (forConfig && c) {
          await loadFormatSettingsForBuffer({
            client: c,
            projectId: projectId(),
            key: settledKey,
            buffer: forConfig,
            sessionId: sourceSessionId(),
          });
        }
        if (!isCurrent()) return;
        scheduleFilesHotExitPersist(projectId());
      } catch (err: unknown) {
        if (!isCurrent() || (err instanceof DOMException && err.name === "AbortError")) return;
        flushFilesDraftSyncFor(projectId(), bufferKey);
        const current = projectFilesState(projectId()).byKey[bufferKey];
        if (!sourceLoaded && current && !filesBufferNeedsBody(current) && (current.dirty || current.editRevision !== editRevision)) {
          finishFilesBufferLoad(projectId(), bufferKey);
          return;
        }
        if (err instanceof DocumentCapacityError) {
          setFilesBufferCapacityError(projectId(), bufferKey, err.message);
          return;
        }
        // Directory targets reveal folders in the tree.
        if (
          !sourceLoaded &&
          err instanceof LycaonApiError &&
          err.code === "source_not_found" &&
          !isWorkerFileBuffer(buf)
        ) {
          const wt = bufferCheckoutWorktreeId(projectId(), buf, activeProjectWorktreeIds(projectId()));
          const listing = await recoverPickRefusal("read", { projectId: projectId(), worktreeIds: wt }, (ids) => ids
            ? c.browseProjectSource(projectId(), { rootId: buf.rootId, dir: buf.path }, sourceSessionId(), ids)
            : c.browseProjectSource(projectId(), { rootId: buf.rootId, dir: buf.path }, sourceSessionId())
          ).catch(() => null);
          if (!isCurrent()) return;
          if (listing) {
            if (!closeFilesBuffer(projectId(), bufferKey)) return;
            setProjectFilesRevealRequest({
              projectId: projectId(),
              rootId: listing.root_id?.trim() || buf.rootId,
              path: listing.dir?.trim() || buf.path,
              isDir: true,
            });
            return;
          }
        }
        if (!sourceLoaded && err instanceof BackendTransportError && transportFailures < TRANSPORT_RETRY_LIMIT) {
          // The buffer stays loading, so a dropped open retries instead of replacing the file with an error.
          const retry = setTimeout(() => {
            retries.delete(retry);
            const pending = projectFilesState(projectId()).byKey[bufferKey];
            if (pending?.loading && live()) loadBuffer(pending, transportFailures + 1);
          }, 1000 * 2 ** transportFailures);
          retries.add(retry);
          return;
        }
        if (!sourceLoaded) {
          applyProjectSourceLoadFailure(projectId(), bufferKey, err);
          if (
            err instanceof LycaonApiError &&
            err.code === "source_not_found"
          ) {
            const missing = projectFilesState(projectId()).byKey[bufferKey];
            if (missing?.fileId) loadVersionHistory(missing);
          }
        } else {
          scheduleFilesHotExitPersist(projectId());
        }
      } finally {
        await adoption?.catch(() => undefined);
        reservation?.release();
        bufferLoadRequests.finish(requestKey, loadToken);
        sharedBufferReadGenerations.finish(requestKey, readGeneration);
      }
    })();
  };

  /** An explicit encoding choice rereads the source without joining its document. */
  const reopenBufferAs = (buf: FileBuffer, decodeAs: "utf-16le" | "utf-16be") => {
    const c = client();
    if (!c) return;
    const bufferKey = buf.key;
    const requestKey = bufferRequestIdentity(projectId(), buf);
    let settledKey = bufferKey;
    // An explicit reopen is always a new opening that supersedes any in-flight load.
    const reopenToken = bufferLoadRequests.begin(requestKey, {});
    if (reopenToken == null) return;
    const readGeneration = sharedBufferReadGenerations.begin(requestKey);
    markFilesBufferLoading(projectId(), bufferKey);
    const isCurrent = () =>
      bufferLoadRequests.isCurrent(requestKey, reopenToken) &&
      sharedBufferReadGenerations.isCurrent(requestKey, readGeneration) &&
      projectFilesState(projectId()).byKey[settledKey] != null;
    void (async () => {
      try {
        if (buf.jobId && !buf.workspaceKey) {
          throw new Error(WORKER_WORKSPACE_UNAVAILABLE);
        }
        const isWorker = isWorkerFileBuffer(buf);
        const wt = isWorker ? undefined : bufferCheckoutWorktreeId(projectId(), buf, activeProjectWorktreeIds(projectId()));
        const res = await recoverPickRefusal("read", { projectId: projectId(), worktreeIds: wt }, (ids) => c.getProjectSource(projectId(), buf.path, {
          ...(buf.workspaceKey ? { workspaceKey: buf.workspaceKey, ...(buf.incarnation ? { expectedIncarnation: buf.incarnation } : {}) } : {}),
          rootId: buf.rootId || undefined,
          fileId: isWorker ? undefined : outsideFileId(projectId(), buf),
          sessionId: sourceSessionId(),
          ...(ids ? { worktreeId: ids } : {}),
          decodeAs,
        }));
        if (!isCurrent()) return;
        if (res.workspace_kind !== (isWorker ? "worker" : "project")) {
          throw new Error("Source read returned the wrong workspace kind.");
        }
        const linkedCheckout = Boolean(buf.worktreeId || (buf.branchId && buf.branchId !== ""));
        if (!isWorker && !linkedCheckout && res.workspace_id !== filesWorkspaceId()) {
          refreshProjectWorkspace(res.workspace_id);
          return;
        }
        settledKey = applyFilesBufferLoad(projectId(), bufferKey, res);
        const loaded = projectFilesState(projectId()).byKey[settledKey];
        if (loaded) {
          void loadFormatSettingsForBuffer({ client: c, projectId: projectId(), key: settledKey, buffer: loaded, sessionId: sourceSessionId() });
        }
      } catch (err: unknown) {
        if (!isCurrent()) return;
        const painted = projectFilesState(projectId()).byKey[settledKey];
        if (painted && !painted.loading) return;
        applyProjectSourceLoadFailure(projectId(), settledKey, err);
      } finally {
        bufferLoadRequests.finish(requestKey, reopenToken);
        sharedBufferReadGenerations.finish(requestKey, readGeneration);
      }
    })();
  };

  return { loadBuffer, reopenBufferAs };
}
