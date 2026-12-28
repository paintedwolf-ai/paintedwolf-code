import { getOwner, onCleanup } from "solid-js";
import { isWorkerFileBuffer } from "./project-files-buffer-kind.ts";
import { filesBufferText } from "../documents/files-buffer-state.ts";
import type { ProjectSourceReadResponse } from "../../api/types.ts";
import { prefersReducedMotion } from "../../platform/interaction/reduced-motion.ts";
import { normalizeEolForEditor } from "../../components/source/editor/eol.ts";
import { sourceSaveErrorMessage } from "../../components/source/editor/source-editor-model.ts";
import { noteReviewChangeStats } from "../review/review-live.ts";
import { burstRemainingMs, consumeBurstMs, lastBufferTypedAt } from "../documents/buffer-typing.ts";
import { evictEditorDocument, observeEditorDocument, editorReplica } from "../documents/editor-document.ts";
import { bufferRequestIdentity, sharedBufferReadGenerations } from "./files-buffer-request-tracking.ts";
import { flushFilesDraftSyncFor } from "../documents/files-draft-sync.ts";
import { dropFilesEditorHandlers, getFilesEditorView } from "../editor/files-editor-host.ts";
import { readFileBufferSource } from "../source/files-source-read.ts";
import { PLAYBACK_BURST_BUDGET_MS, PLAYBACK_EVENT_BUDGET_MS, computeLineHunks, playHunks, type PlaybackSession } from "../walk/hunk-playback.ts";
import { isComposedBufferKind } from "../documents/project-files-buffer-kind.ts";
import { applyFilesBufferLoad } from "../documents/project-files-buffer-io.ts";
import { filesBufferNeedsBody, projectFilesState, type FileBuffer } from "../documents/files-buffer-state.ts";
import { applyProjectSourceLoadFailure } from "../components/project-files-load-error.ts";
import { type FileBufferKey } from "../components/project-files-model.ts";
import type { FilesScope } from "../components/files-scope.ts";

type BufferRefreshDependencies = Pick<FilesScope, "projectId" | "client" | "sourceSessionId" | "state" |
  "dropFileVersionState" | "loadVersionHistory" | "setSaveError" | "versionForBuffer"> & {
  reloadFormatSettings: (key: FileBufferKey) => void;
  flashUpdatedNote: () => void;
  shouldApply: () => boolean;
};

export function createBufferRefresh({ projectId, client, sourceSessionId, state, dropFileVersionState,
  loadVersionHistory, setSaveError, versionForBuffer,
  reloadFormatSettings, flashUpdatedNote, shouldApply }: BufferRefreshDependencies) {
  const cleanRefreshRequests = sharedBufferReadGenerations;
  type ActivePlayback = {
    session: PlaybackSession;
    started: number;
    consumed: boolean;
    projectId: string;
    key: FileBufferKey;
  };
  const activePlaybacks = new Map<string, ActivePlayback>();
  const consumePlaybackBurstOnce = (entry: ActivePlayback) => {
    if (entry.consumed) return;
    entry.consumed = true;
    consumeBurstMs(
      entry.projectId,
      entry.key,
      Math.max(0, Date.now() - entry.started),
      PLAYBACK_BURST_BUDGET_MS,
    );
  };
  const cancelActivePlayback = (playbackKey: string) => {
    const existing = activePlaybacks.get(playbackKey);
    if (!existing) return;
    activePlaybacks.delete(playbackKey);
    consumePlaybackBurstOnce(existing);
    existing.session.cancel();
  };
  if (getOwner()) {
    onCleanup(() => {
      for (const playbackKey of [...activePlaybacks.keys()]) {
        cancelActivePlayback(playbackKey);
      }
    });
  }
  type CleanBufferRefresh = {
    requestKey: string;
    generation: number;
    editRevision: number;
    baseSha256: string | null;
    path: string;
    rootId: string;
  };
  const canApplyCleanRefresh = (buf: FileBuffer, refresh: CleanBufferRefresh) => {
    const current = projectFilesState(projectId()).byKey[buf.key];
    return (
      shouldApply() && cleanRefreshRequests.isCurrent(refresh.requestKey, refresh.generation) &&
      current != null &&
      !filesBufferNeedsBody(current) &&
      current.path === refresh.path &&
      current.rootId === refresh.rootId &&
      !current.loading &&
      !versionForBuffer(current) &&
      !current.dirty &&
      current.editRevision === refresh.editRevision &&
      current.baseSha256 === refresh.baseSha256
    );
  };

  const applyCleanDiskContent = (
    buf: FileBuffer,
    content: string,
    res: ProjectSourceReadResponse,
    refresh: CleanBufferRefresh,
  ) => {
    let staleReported = false;
    const canApply = () => canApplyCleanRefresh(buf, refresh);
    const discardStale = () => {
      if (
        !shouldApply() || staleReported ||
        !cleanRefreshRequests.isCurrent(
          refresh.requestKey,
          refresh.generation,
        )
      ) {
        return;
      }
      staleReported = true;
      const current = projectFilesState(projectId()).byKey[buf.key];
      cleanRefreshRequests.finish(refresh.requestKey, refresh.generation);
      if (!current || filesBufferNeedsBody(current)) return;
      void observeEditorDocument(projectId(), current).catch(() => undefined);
    };
    if (!shouldApply()) return;
    flushFilesDraftSyncFor(projectId(), buf.key);
    if (!canApply()) {
      discardStale();
      return;
    }
    const current = projectFilesState(projectId()).byKey[buf.key];
    if (!current) return;
    const pid = projectId();
    const playbackKey = `${pid}\0${buf.key}`;
    if (current.kind === "text" && editorReplica(current.documentId) && !res.deleted && !res.binary && !res.over_limit) {
      cancelActivePlayback(playbackKey);
      cleanRefreshRequests.finish(refresh.requestKey, refresh.generation);
      void observeEditorDocument(pid, current).catch((error) => { if (shouldApply()) setSaveError(sourceSaveErrorMessage(error)); });
      return;
    }
    const before = filesBufferText(current);
    const { text: after } = normalizeEolForEditor(content);
    if (res.deleted || current.deleted || before === after || current.kind !== "text" || res.binary || res.over_limit) {
      if (!canApply()) {
        discardStale();
        return;
      }
      cancelActivePlayback(playbackKey);
      if (current.kind !== "text" || res.binary || res.over_limit) {
        dropFilesEditorHandlers(pid, buf.key);
      }
      const previousDocumentId = current.documentId;
      const settledKey = applyFilesBufferLoad(pid, buf.key, res);
      const settled = projectFilesState(pid).byKey[settledKey];
      // A tombstone, binary, or over-limit rewrite leaves no text document behind.
      if (previousDocumentId && (settled?.deleted || res.binary || res.over_limit)) {
        void evictEditorDocument(previousDocumentId).catch((error) => { if (shouldApply()) setSaveError(sourceSaveErrorMessage(error)); });
      }
      if (settled?.deleted) {
        dropFileVersionState(settledKey);
        loadVersionHistory(settled);
      } else {
        reloadFormatSettings(settledKey);
      }
      cleanRefreshRequests.finish(refresh.requestKey, refresh.generation);
      return;
    }
    const view = getFilesEditorView(pid, buf.key);
    const visible = state().activeKey === buf.key && view != null;
    const hunks = computeLineHunks(before, after);
    let added = 0;
    let removed = 0;
    for (const h of hunks) {
      if (h.kind === "insert") added += h.afterEnd - h.afterStart;
      if (h.kind === "delete") removed += h.beforeEnd - h.beforeStart;
    }
    if (!isWorkerFileBuffer(buf) && (added > 0 || removed > 0)) {
      noteReviewChangeStats(pid, buf.rootId, buf.path, { added, removed });
    }
    const finishStore = () => {
      if (!canApply()) {
        discardStale();
        return;
      }
      const settledKey = applyFilesBufferLoad(pid, buf.key, res);
      reloadFormatSettings(settledKey);
      cleanRefreshRequests.finish(refresh.requestKey, refresh.generation);

      dropFilesEditorHandlers(pid, buf.key);
      flashUpdatedNote();
    };
    // Charge and cancel any in-flight playback before reading the remaining
    // burst budget so a successor only sees post-charge capacity.
    cancelActivePlayback(playbackKey);
    if (!view || !visible) {
      finishStore();
      return;
    }
    const remaining = burstRemainingMs(
      pid,
      buf.key,
      PLAYBACK_BURST_BUDGET_MS,
      PLAYBACK_BURST_BUDGET_MS,
    );
    const started = Date.now();
    const session = playHunks(view, before, after, {
      reducedMotion: prefersReducedMotion(),
      lastTypedAt: lastBufferTypedAt(pid, buf.key),
      visible: true,
      eventBudgetMs: PLAYBACK_EVENT_BUDGET_MS,
      burstRemainingMs: remaining,
      canSettle: canApply,
      onDiscarded: discardStale,
      onSettled: () => finishStore(),
    });
    const entry: ActivePlayback = {
      session,
      started,
      consumed: false,
      projectId: pid,
      key: buf.key,
    };
    activePlaybacks.set(playbackKey, entry);
    const settlePlayback = () => {
      if (activePlaybacks.get(playbackKey) === entry) {
        activePlaybacks.delete(playbackKey);
      }
      consumePlaybackBurstOnce(entry);
    };
    void session.done.then(settlePlayback, settlePlayback);
  };

  const refreshBufferPresentation = (buf: FileBuffer) => {
    const c = client();
    if (
      !shouldApply() || !c ||
      isComposedBufferKind(buf.kind) ||
      filesBufferNeedsBody(buf) ||
      buf.loading ||
      versionForBuffer(buf)
    ) return;
    const requestKey = bufferRequestIdentity(projectId(), buf);
    const generation = cleanRefreshRequests.begin(requestKey);
    const refresh = {
      requestKey,
      generation,
      editRevision: buf.editRevision,
      baseSha256: buf.baseSha256,
      path: buf.path,
      rootId: buf.rootId,
    };
    void readFileBufferSource(c, projectId(), buf, sourceSessionId()).then(
      (res) => {
        if (!shouldApply() || !cleanRefreshRequests.isCurrent(requestKey, generation)) return;
        const expectedKind = isWorkerFileBuffer(buf) ? "worker" : "project";
        if (res.workspace_kind !== expectedKind) {
          cleanRefreshRequests.finish(requestKey, generation);
          return;
        }
        applyCleanDiskContent(buf, res.content, res, refresh);
      },
      (err: unknown) => {
        if (!shouldApply()) return;
        flushFilesDraftSyncFor(projectId(), buf.key);
        const canApply = canApplyCleanRefresh(buf, refresh);
        cleanRefreshRequests.finish(requestKey, generation);
        if (!canApply) return;
        applyProjectSourceLoadFailure(projectId(), buf.key, err);
      },
    );
  };

  return refreshBufferPresentation;
}
