import { isSnapshotBuffer, previewBufferKey, type FileBufferSource, type PreviewBufferSource } from "./file-buffer-source.ts";
import { snapshot } from "solid-js";
import { resolveWorkerBufferFacts } from "../source/worker-workspaces.ts";
import { chatContentDocumentKey, type ChatContentDocument } from "../../chat/transcript/content/chat-content-document.ts";
import { defaultEol } from "../../components/source/editor/eol.ts";
import { isWorkerFileBuffer, isComposedBufferKind, type FileBufferKind } from "./project-files-buffer-kind.ts";
import {
  closeTargetKeys,
  orderWithPinnedGroup,
  type CloseFamily,
} from "../tabs/files-tab-strip.ts";
import {
  diffsBufferKey,
  fileBufferKey,
  fileDisplayName,
  neighborKeyAfterClose,
  retargetPathUnderPath,
  walkPageBufferKey,
  type FileBufferKey,
} from "../components/project-files-model.ts";
import type { WalkGroupStep } from "../walk/walk-model.ts";
import { diffsAddressKey, type DiffsAddress } from "../review/diffs-address.ts";
import {
  flushFilesDraftSyncFor,
  cancelFilesDraftSyncFor,
  resetFilesDraftSyncForTests,
} from "./files-draft-sync.ts";
import {
  discardEditorDocument,
  evictEditorDocument,
  scheduleEditorDocumentDraft,
  flushEditorDocumentDraft,
  forgetEditorDocument,
  retainEditorDocument,
  editorReplica,
} from "./editor-document.ts";
import {
  type AimOrigin,
  type BufferOpenIntent,
  type FileBuffer,
  type FileDiffPreview,
  type GitReviewSelection,
  type ProjectFilesState,
  bufferKeyAtAddress,
  clearFilesStoresForTests,
  emptyFilesState,
  ensureProject,
  focusBuffer,
  nextBufferPayloadGeneration,
  projectFilesState,
  projectFilesStateIfPresent,
  setFilesStore,
} from "./files-buffer-state.ts";
import { discardFilesBufferDraft } from "./project-files-buffer-io.ts";
import { clearWorkerWorkspacesForTests } from "../source/worker-workspaces.ts";
import { documentResidency, documentResourceKey } from "./document-residency.ts";
import {
  branchIdForWorktree,
  workspaceRootCheckout,
  worktreeIdFromBranchId,
} from "../source/files-checkout-scope.ts";

/** A replaced preview keeps its document until nothing presents it and no tab has reopened it. */
function releaseReplacedDocument(projectId: string, documentId: string | null | undefined): void {
  if (!documentId) return;
  void documentResidency.whenUnprotected(documentResourceKey(projectId, { documentId })).then(() => {
    if (Object.values(projectFilesState(projectId).byKey).some((buffer) => buffer.documentId === documentId)) return false;
    return evictEditorDocument(documentId);
  }).catch(() => undefined);
}

function clearOtherPreviews(state: ProjectFilesState, exceptKey: FileBufferKey | null): void {
  for (const key of state.order) {
    if (key === exceptKey) continue;
    const buf = state.byKey[key];
    if (buf?.preview) buf.preview = false;
  }
}

export function openFilesBuffer(
  projectId: string,
  args: {
    rootId: string;
    rootLabel: string;
    fileId?: string;
    documentId?: string;
    path: string;
    intent: BufferOpenIntent;
    jobId?: string;
    previewSource?: PreviewBufferSource;
    workspaceKey?: string;
    incarnation?: string;
    workerLabel?: string;
    workerDisplayPrefix?: string;
    workerChange?: import("../../api/types.ts").WorkerWorkspaceChangeKind;
    workerRenamedFrom?: string;
    workerChangesUnavailable?: boolean;
    workerChangeKnown?: boolean;
    revealLine?: number;
    revealColumn?: number;
    revealEndLine?: number;
    revealFocus?: boolean;
    condenseContext?: boolean;
    /** Initial pane while the source read is pending. */
    kind?: FileBufferKind;
    decodeAs?: "utf-16le" | "utf-16be";
    pinned?: boolean;
    preview?: boolean;
    diffPreview?: FileDiffPreview;
    /** The group step a walk page presents; keys the buffer by step. */
    walkStep?: WalkGroupStep;
    walkGitSelection?: GitReviewSelection;
    /** The comparison a diffs page reads; keys the buffer by comparison. */
    diffs?: DiffsAddress;
    chatContent?: ChatContentDocument;
    briefingRecordId?: string;
    /** Tab name for a pane with no path to name it. */
    name?: string;
    /** Who is aiming; a reader unless the open follows a presentation. */
    origin?: AimOrigin;
    branchId?: string;
    worktreeId?: string;
    workspaceId?: string;
    checkoutLabel?: string;
  },
): FileBufferKey {
  const jobId = args.jobId?.trim() || undefined;
  const workspaceKey = args.workspaceKey?.trim() || undefined;
  const composed = isComposedBufferKind(args.kind ?? "text");
  const isWorker = !args.previewSource && isWorkerFileBuffer({ kind: args.kind, workspaceKey, jobId });
  const scope: FileBufferSource = args.previewSource?.source === "trust_change"
    ? { source: "trust_change", reviewId: args.previewSource.reviewId, changeId: args.previewSource.changeId }
    : args.previewSource?.source === "git_preview"
      ? { source: "git_preview", changeId: args.previewSource.changeId, beforeCommit: args.previewSource.beforeCommit, afterCommit: args.previewSource.afterCommit }
      : isWorker
        ? { source: "worker_job", ...(jobId ? { jobId } : {}) }
        : {};
  const workerFacts = isWorker && workspaceKey
    ? resolveWorkerBufferFacts(projectId, {
        workspaceKey,
        rootId: args.rootId,
        path: args.path,
        workerLabel: args.workerLabel,
        workerDisplayPrefix: args.workerDisplayPrefix,
        workerChange: args.workerChange,
        workerRenamedFrom: args.workerRenamedFrom,
        workerChangesUnavailable: args.workerChangesUnavailable,
        workerChangeKnown: args.workerChangeKnown,
      })
    : undefined;
  const origin = args.origin ?? "reader";
  ensureProject(projectId);
  const rootMeta = !scope.source && !isWorker && !composed ? workspaceRootCheckout(projectId, args.rootId) : undefined;
  const resolvedBranchId = !scope.source && !isWorker && !composed
    ? args.branchId ?? (args.worktreeId ? branchIdForWorktree(projectId, args.rootId, args.worktreeId) : args.documentId ? undefined : rootMeta?.branchId)
    : undefined;
  const resolvedWorktreeId = !scope.source && !isWorker && !composed
    ? args.worktreeId?.trim() || worktreeIdFromBranchId(resolvedBranchId) || (resolvedBranchId !== undefined && resolvedBranchId === rootMeta?.branchId ? rootMeta?.worktreeId : undefined)
    : undefined;
  const keyBranchTag = resolvedBranchId;
  let key = args.kind === "chat" && args.chatContent ? chatContentDocumentKey(args.chatContent)
    : args.kind === "trust" ? `trust:${projectId}`
    : args.kind === "briefing" && args.briefingRecordId ? `briefing:${args.briefingRecordId}`
    : args.kind === "walk" && args.walkStep ? walkPageBufferKey(args.walkStep.key)
    : args.kind === "diffs" && args.diffs ? diffsBufferKey(diffsAddressKey(args.diffs))
    : args.previewSource ? previewBufferKey(args.rootId, args.path, args.previewSource)
    : fileBufferKey(args.rootId, args.path, jobId, args.fileId, keyBranchTag, workspaceKey);
  setFilesStore(projectId, (state) => {
    if (!args.previewSource && !composed && !args.fileId && !args.documentId && !state.byKey[key]) {
      const addressed = bufferKeyAtAddress(state, args.rootId, args.path, jobId, resolvedBranchId, workspaceKey);
      if (addressed) key = addressed;
    }
    const existing = state.byKey[key];
    if (existing) {
      if (args.fileId && existing.fileId === args.fileId && existing.rootId === args.rootId) existing.rootLabel = args.rootLabel;
      if (workspaceKey) existing.workspaceKey = workspaceKey;
      if (args.incarnation?.trim()) existing.incarnation = args.incarnation.trim();
      if (workerFacts?.workerLabel) existing.workerLabel = workerFacts.workerLabel;
      if (workerFacts?.workerDisplayPrefix !== undefined) existing.workerDisplayPrefix = workerFacts.workerDisplayPrefix;
      if (workerFacts?.workerChange !== undefined) existing.workerChange = workerFacts.workerChange;
      if (workerFacts?.workerRenamedFrom !== undefined) existing.workerRenamedFrom = workerFacts.workerRenamedFrom;
      if (workerFacts?.workerChangesUnavailable !== undefined) existing.workerChangesUnavailable = workerFacts.workerChangesUnavailable;
      if (workerFacts?.workerChangeKnown !== undefined) existing.workerChangeKnown = workerFacts.workerChangeKnown;
      if (args.revealLine != null) existing.revealLine = args.revealLine;
      if (args.revealColumn != null) existing.revealColumn = args.revealColumn;
      else if (args.revealLine != null) existing.revealColumn = null;
      if (args.revealEndLine != null) existing.revealEndLine = args.revealEndLine;
      else if (args.revealLine != null) existing.revealEndLine = null;
      if (args.revealFocus) existing.revealFocus = true;
      if (args.condenseContext && existing.kind === "text") existing.condenseContext = true;
      if (args.intent === "permanent" && existing.preview) existing.preview = false;
      if (args.kind === "diff") {
        existing.rootId = args.rootId;
        existing.rootLabel = args.rootLabel;
        existing.path = args.path;
        existing.name = fileDisplayName(args.path);
        existing.diffPreview = args.diffPreview;
      }
      if (args.kind === "chat") { existing.chatContent = args.chatContent; existing.name = args.name ?? "Chat content"; }
      if (args.kind === "trust") existing.name = args.name ?? "Trust changes";
      if (args.kind === "briefing") existing.name = args.name ?? "Summary evidence";
      if (args.kind === "diffs" && args.diffs) {
        existing.diffs = args.diffs;
        if (args.name) existing.name = args.name;
      }
      if (args.kind === "walk") {
        existing.walkStep = args.walkStep;
        if (args.walkGitSelection) existing.walkGitSelection = args.walkGitSelection;
        if (args.name) existing.name = args.name;
      }
      focusBuffer(state, key, origin);
      retainEditorDocument(existing);
      return;
    }

    const wantPreview = args.preview === true || (args.intent === "transient" && args.pinned !== true);
    const pinned = args.pinned === true;
    const preview = pinned ? false : wantPreview;

    if (preview) {
      // Clean previews reuse their strip position; dirty previews become permanent.
      const previewKey = state.order.find((k) => {
        const candidate = state.byKey[k];
        return candidate?.preview && !candidate.dirty;
      });
      if (previewKey && previewKey !== key) {
        const idx = state.order.indexOf(previewKey);
        releaseReplacedDocument(projectId, state.byKey[previewKey]?.documentId);
        delete state.byKey[previewKey];
        if (idx >= 0) state.order[idx] = key;
        else state.order.push(key);
      } else {
        state.order.push(key);
      }
      clearOtherPreviews(state, key);
    } else {
      state.order.push(key);
    }

    state.byKey[key] = {
      key, rootId: args.rootId, rootLabel: args.rootLabel, fileId: args.fileId?.trim() || null,
      path: args.path, name: args.name ?? fileDisplayName(args.path),
      documentId: args.documentId ?? null, documentRevision: null,
      ...(args.workspaceId ? { workspaceId: args.workspaceId } : {}),
      ...(resolvedBranchId !== undefined ? { branchId: resolvedBranchId } : {}),
      ...(resolvedWorktreeId ? { worktreeId: resolvedWorktreeId } : {}),
      ...(args.checkoutLabel ? { checkoutLabel: args.checkoutLabel } : {}),
      ...scope,
      ...(isWorker && workspaceKey ? { workspaceKey } : {}),
      ...(isWorker && args.incarnation?.trim() ? { incarnation: args.incarnation.trim() } : {}),
      ...(workerFacts?.workerLabel ? { workerLabel: workerFacts.workerLabel } : {}),
      ...(workerFacts?.workerDisplayPrefix !== undefined ? { workerDisplayPrefix: workerFacts.workerDisplayPrefix } : {}),
      ...(workerFacts?.workerChange !== undefined ? { workerChange: workerFacts.workerChange } : {}),
      ...(workerFacts?.workerRenamedFrom !== undefined ? { workerRenamedFrom: workerFacts.workerRenamedFrom } : {}),
      ...(workerFacts?.workerChangesUnavailable !== undefined ? { workerChangesUnavailable: workerFacts.workerChangesUnavailable } : {}),
      ...(workerFacts?.workerChangeKnown ? { workerChangeKnown: true } : {}),
      ...(isWorker && workspaceKey ? { workerFault: null } : {}),
      loading: true, sourcePresent: false, loadError: null,
      content: { state: "unloaded" }, payloadGeneration: nextBufferPayloadGeneration(),
      eol: defaultEol(), baseEol: defaultEol(), mixedEol: false, baseMixedEol: false,
      detectedIndent: undefined, indentOverride: undefined, editorConfig: undefined, formatSources: undefined,
      baseSha256: null, sizeBytes: 0, kind: args.kind ?? "text", mime: null, mtime: null,
      overLimit: false, encoding: args.decodeAs ?? null, writable: null,
      unsupportedEncodingDetected: null, dirty: false, editRevision: 0,
      preview, pinned, diverged: false, heldAgentVersionId: null, closeError: null,
      ...(args.kind === "diff" || args.diffPreview ? { diffPreview: args.diffPreview } : {}),
      ...(args.kind === "chat" ? { chatContent: args.chatContent } : {}),
      ...(args.kind === "briefing" ? { briefingRecordId: args.briefingRecordId } : {}),
      ...(args.kind === "walk" ? { walkStep: args.walkStep, walkGitSelection: args.walkGitSelection } : {}),
      ...(args.kind === "diffs" ? { diffs: args.diffs } : {}),
    };
    if (args.revealLine != null) state.byKey[key]!.revealLine = args.revealLine;
    if (args.revealColumn != null) state.byKey[key]!.revealColumn = args.revealColumn;
    if (args.revealEndLine != null) state.byKey[key]!.revealEndLine = args.revealEndLine;
    if (args.revealFocus) state.byKey[key]!.revealFocus = true;
    if (args.condenseContext) state.byKey[key]!.condenseContext = true;
    // A composed pane has no read to wait for.
    if (args.kind && isComposedBufferKind(args.kind)) {
      state.byKey[key]!.loading = false;
      state.byKey[key]!.kind = args.kind;
    }
    // Restored pinned tabs stay in the pinned group.
    if (pinned) state.order = orderWithPinnedGroup(state.order, state.byKey);
    focusBuffer(state, key, origin);
  });
  return key;
}

/** Lease released, reused by a reopen, or restored with the tab after failure. */
export type FilesBufferRelease = "released" | "superseded" | "restored";

export const FILES_CLOSE_FAILED_MESSAGE =
  "Couldn't close this tab safely, so it was kept open with its draft. Close it again to retry.";

export const FILES_PLACE_TAKEN_MESSAGE =
  "Another file is at this place now, and your latest edits couldn't be sent. This tab stays open so you can copy them.";

type ClosingBuffer = {
  buffer: FileBuffer;
  released: Promise<FilesBufferRelease>;
};

const closingBuffers = new Map<string, Set<ClosingBuffer>>();

/** Resolves the tabs affected by a close action. */
export function filesCloseTargetKeys(
  projectId: string,
  family: CloseFamily,
  focusKey: FileBufferKey | null,
): FileBufferKey[] {
  const state = projectFilesState(projectId);
  return closeTargetKeys(family, state.order, state.byKey, focusKey);
}

/** Removes `key` and passes the aim to its neighbour when it held it. */
function detachBuffer(state: ProjectFilesState, key: FileBufferKey): void {
  const aimedKey = state.pendingKey ?? state.activeKey;
  const successor = aimedKey === key
    ? neighborKeyAfterClose(state.order, key)
    : null;
  state.order = state.order.filter((k) => k !== key);
  delete state.byKey[key];
  if (state.pendingKey === key) state.pendingKey = null;
  if (state.activeKey === key) {
    // Nothing is left on screen, so the aim presents as it arrives.
    state.activeKey = state.pendingKey;
    state.pendingKey = null;
  }
  if (aimedKey !== key) return;
  if (successor) {
    focusBuffer(state, successor, "reader");
    return;
  }
  state.activeKey = null;
  state.pendingKey = null;
  state.aimOrigin = null;
}

/** Restores a failed close unless the address is already open. */
function restoreClosedBuffer(
  projectId: string,
  buffer: FileBuffer,
  index: number,
): boolean {
  let restored = false;
  setFilesStore(
    projectId,
    (state) => {
      if (state.byKey[buffer.key]) return;
      if (!isSnapshotBuffer(buffer.source) && bufferKeyAtAddress(state, buffer.rootId, buffer.path, buffer.jobId, buffer.branchId, buffer.workspaceKey)) return;
      const suspended = buffer.content.state === "document" && !editorReplica(buffer.documentId);
      state.byKey[buffer.key] = {
        ...buffer,
        ...(suspended ? { content: { state: "suspended" as const, generation: buffer.editRevision }, payloadGeneration: nextBufferPayloadGeneration(), loading: false } : {}),
        preview: false,
        closeError: FILES_CLOSE_FAILED_MESSAGE,
      };
      state.order.splice(Math.min(index, state.order.length), 0, buffer.key);
      state.order = orderWithPinnedGroup(state.order, state.byKey);
      if (!state.activeKey && !state.pendingKey) focusBuffer(state, buffer.key, "reader");
      restored = true;
    },
  );
  return restored;
}

async function releaseClosedBuffer(
  projectId: string,
  buffer: FileBuffer,
  index: number,
  discard: boolean,
): Promise<FilesBufferRelease> {
  try {
    if (discard && !editorReplica(buffer.documentId)?.gone) await discardEditorDocument(projectId, buffer);
    return (await evictEditorDocument(buffer.documentId)) ? "released" : "superseded";
  } catch {
    return restoreClosedBuffer(projectId, buffer, index) ? "restored" : "superseded";
  }
}

/** Failed document release restores the closed tab and its draft. */
export function closeFilesBuffer(
  projectId: string,
  key: FileBufferKey,
  options: { discardDraft?: boolean } = {},
): Promise<FilesBufferRelease> | null {
  ensureProject(projectId);
  // Materialize typed input before the buffer leaves the store.
  flushFilesDraftSyncFor(projectId, key);
  let state = projectFilesState(projectId);
  if (options.discardDraft && state.byKey[key]?.dirty && !state.byKey[key]?.documentId) {
    discardFilesBufferDraft(projectId, key);
    state = projectFilesState(projectId);
  }
  const buffer = state.byKey[key];
  if (!buffer) return null;
  if (buffer.dirty && !isWorkerFileBuffer(buffer) && !buffer.documentId) return null;
  const replica = editorReplica(buffer.documentId);
  if (!options.discardDraft && replica?.gone && replica.pendingCount) return null;
  const discard = options.discardDraft === true && buffer.dirty && buffer.documentId != null;
  if (buffer.dirty && buffer.documentId && !discard) scheduleEditorDocumentDraft(projectId, buffer);
  const index = state.order.indexOf(key);
  const closed = { ...snapshot(buffer), closeError: null };
  setFilesStore(projectId, (current) => detachBuffer(current, key));

  const closing = closingBuffers.get(projectId) ?? new Set<ClosingBuffer>();
  closingBuffers.set(projectId, closing);
  const entry: ClosingBuffer = {
    buffer: closed,
    released: releaseClosedBuffer(projectId, closed, index, discard).finally(() => {
      closing.delete(entry);
      if (closing.size === 0 && closingBuffers.get(projectId) === closing) {
        closingBuffers.delete(projectId);
      }
    }),
  };
  closing.add(entry);
  return entry.released;
}

/**
 * Closes a tab whose place another file took, once the host has everything typed
 * in it. A tab whose text can't be sent stays open and says why.
 */
export async function closeReplacedFilesBuffer(projectId: string, key: FileBufferKey): Promise<void> {
  flushFilesDraftSyncFor(projectId, key);
  const buffer = projectFilesState(projectId).byKey[key];
  if (!buffer) return;
  const { rootId, path } = buffer;
  const replica = editorReplica(buffer.documentId);
  let sent = !buffer.dirty && !replica?.dirty;
  if (!sent && replica) {
    scheduleEditorDocumentDraft(projectId, buffer);
    sent = await flushEditorDocumentDraft(buffer.documentId).then(() => true, () => false);
  }
  const current = projectFilesState(projectId).byKey[key];
  if (!current || current.rootId !== rootId || current.path !== path) return;
  if (sent && closeFilesBuffer(projectId, key)) return;
  setFilesStore(projectId, (state) => {
    const kept = state.byKey[key];
    if (kept) kept.closeError = FILES_PLACE_TAKEN_MESSAGE;
  });
}

/** Closes many keys, stopping at the first that cannot close; the aim follows each. */
export function closeFilesBuffers(
  projectId: string,
  keys: readonly FileBufferKey[],
  options: { discardDraft?: boolean } = {},
): boolean {
  for (const key of keys) {
    if (!closeFilesBuffer(projectId, key, options)) return false;
  }
  return true;
}

export function retargetFilesBufferStoreUnderPath(
  projectId: string,
  rootId: string,
  fromPath: string,
  toPath: string,
  toRootId = rootId,
  staying: readonly string[] = [],
): void {
  ensureProject(projectId);
  setFilesStore(
    projectId,
    (state) => {
      const updates: { oldKey: FileBufferKey; buf: FileBuffer }[] = [];
      for (const key of state.order) {
        const buf = state.byKey[key];
        if (!buf || buf.rootId !== rootId) continue;
        if (buf.source || isWorkerFileBuffer(buf)) continue; // Scoped and worker views retain their address.
        const nextPath = retargetPathUnderPath(buf.path, fromPath, toPath, staying);
        if (nextPath == null) continue;
        updates.push({ oldKey: key, buf: { ...buf, rootId: toRootId, path: nextPath } });
      }
      for (const { oldKey, buf } of updates) {
        const newKey = fileBufferKey(buf.rootId, buf.path, buf.jobId, buf.fileId ?? undefined);
        const next: FileBuffer = {
          ...buf,
          key: newKey,
          name: fileDisplayName(buf.path),
        };
        if (newKey === oldKey) {
          // Retained editor panes hold this file identity across path changes.
          Object.assign(state.byKey[oldKey]!, next);
          continue;
        }
        const idx = state.order.indexOf(oldKey);
        if (idx >= 0) state.order[idx] = newKey;
        delete state.byKey[oldKey];
        state.byKey[newKey] = next;
        if (state.activeKey === oldKey) state.activeKey = newKey;
        if (state.pendingKey === oldKey) state.pendingKey = newKey;
      }
    },
  );
}

export function closeFilesBuffersUnderPath(
  projectId: string,
  rootId: string,
  path: string,
): boolean {
  ensureProject(projectId);
  const state = projectFilesStateIfPresent(projectId);
  if (!state) return true;
  const keys: FileBufferKey[] = [];
  for (const key of state.order) {
    const buf = state.byKey[key];
    if (!buf || buf.rootId !== rootId) continue;
    if (buf.path === path || (path !== "." && buf.path.startsWith(`${path}/`))) {
      keys.push(key);
    }
  }
  return closeFilesBuffers(projectId, keys);
}

/** Root detach waits for durable drafts and pending closes. */
export async function prepareFilesRootDetach(
  projectId: string,
  rootId: string,
): Promise<void> {
  ensureProject(projectId);
  // Failed closes restore buffers before their drafts are flushed.
  await Promise.all(
    [...(closingBuffers.get(projectId) ?? [])]
      .filter((closing) => closing.buffer.rootId === rootId)
      .map((closing) => closing.released),
  );
  const state = projectFilesStateIfPresent(projectId);
  if (!state) return;
  const documentIds: string[] = [];
  for (const key of state.order) {
    const buffer = state.byKey[key];
    if (!buffer || buffer.rootId !== rootId) continue;
    flushFilesDraftSyncFor(projectId, key);
    const current = projectFilesStateIfPresent(projectId)?.byKey[key];
    if (current?.dirty && !isWorkerFileBuffer(current) && !current.documentId) {
      throw new Error(`Couldn't preserve the unsaved draft for ${current.path}.`);
    }
    if (current?.documentId) documentIds.push(current.documentId);
  }
  await Promise.all(documentIds.map((id) => flushEditorDocumentDraft(id)));
}

/** Successful root detach retires its local buffers. */
export function dropFilesBuffersForRoot(projectId: string, rootId: string): void {
  const state = projectFilesStateIfPresent(projectId);
  if (!state) return;
  const keys = state.order.filter((key) => state.byKey[key]?.rootId === rootId);
  retireFilesBuffers(projectId, keys);
}

/** Buffer identity survives project registry removal. */
export function dropFilesBuffersForProject(projectId: string): void {
  const state = projectFilesStateIfPresent(projectId);
  if (!state) return;
  retireFilesBuffers(projectId, [...state.order]);
  setFilesStore(projectId, emptyFilesState());
}

function retireFilesBuffers(projectId: string, keys: readonly FileBufferKey[]): void {
  const state = projectFilesStateIfPresent(projectId);
  if (!state) return;
  for (const key of keys) {
    cancelFilesDraftSyncFor(projectId, key);
    forgetEditorDocument(state.byKey[key]?.documentId);
  }
  setFilesStore(
    projectId,
    (current) => {
      const removed = new Set(keys);
      current.order = current.order.filter((key) => !removed.has(key));
      for (const key of keys) delete current.byKey[key];
      if (current.pendingKey && removed.has(current.pendingKey)) {
        current.pendingKey = null;
      }
      if (current.activeKey && removed.has(current.activeKey)) {
        current.activeKey = current.order[0] ?? null;
      }
    },
  );
}

/** Dirty buffers that would be closed by deleting `path`. */
export function dirtyFilesBuffersUnderPath(
  projectId: string,
  rootId: string,
  path: string,
): FileBuffer[] {
  const state = projectFilesStateIfPresent(projectId);
  if (!state) return [];
  const out: FileBuffer[] = [];
  for (const key of state.order) {
    const buf = state.byKey[key];
    if (!buf || buf.rootId !== rootId || !buf.dirty) continue;
    if (path === "." || buf.path === path || buf.path.startsWith(`${path}/`)) {
      out.push(buf);
    }
  }
  return out;
}

export function resetProjectFilesForTests(): void {
  resetFilesDraftSyncForTests();
  closingBuffers.clear();
  clearFilesStoresForTests();
  clearWorkerWorkspacesForTests();
}

export function setWalkGitSelection(projectId: string, key: FileBufferKey, selection: GitReviewSelection): void {
  setFilesStore(projectId, (state) => {
    const buffer = state.byKey[key];
    if (buffer?.kind === "walk") buffer.walkGitSelection = selection;
  });
}
