import { isWorkerFileBuffer } from "../source/file-open-target.ts";
import type { ProjectSourceReadResponse, SourceEncoding } from "../../api/types.ts";
import { detectIndent, type IndentInfo } from "../../components/source/editor/indent-detect.ts";
import { editorConfigPropsFromHost } from "../../components/source/editor/editorconfig.ts";
import { editorConfigSettings, type FormatSources } from "../../components/source/editor/format-settings.ts";
import { defaultEol, normalizeEolForEditor, type EolKind } from "../../components/source/editor/eol.ts";
import { bufferKindFromSourceRead } from "./project-files-buffer-kind.ts";
import { fileBufferKey, type FileBufferKey } from "../components/project-files-model.ts";
import type { FileDocumentOpening } from "./file-document-opening.ts";
import { flushFilesDraftSyncFor, cancelFilesDraftSyncFor } from "./files-draft-sync.ts";
import { getFilesEditorViewDoc, invalidateFilesEditorViewDoc } from "../editor/files-editor-host.ts";
import { retainEditorDocument, editorReplica } from "./editor-document.ts";
import { worktreeIdFromBranchId } from "../source/files-checkout-scope.ts";
import type { EditorEditingBlock } from "./editor-draft.ts";
import {
  type FileBuffer,
  type LoadedDocumentText,
  filesBufferBase,
  filesBufferNeedsBody,
  filesBufferText,
  markFilesDocumentUnavailable,
  projectFilesState,
  setFilesStore,
  settleBufferPresentation,
  type WorkerFault,
} from "./files-buffer-state.ts";

export { type LoadedDocumentText, markFilesDocumentUnavailable };

type EditorDocumentStatus = {
  resolving?: boolean;
  editingBlock?: EditorEditingBlock | null;
  refusal?: string | null;
  participants?: number;
  synchronization?: "preserving" | "pending" | "accepted" | "error";
  workspaceId?: string;
  branchId?: string;
  checkoutUnavailable?: boolean;
  fileId: string;
  documentId: string;
  revision: number;
  diverged: boolean;
  absent: boolean;
  heldAgentVersionId: string | null;
};

type EditorDocumentContent = EditorDocumentStatus & {
  encoding: SourceEncoding;
  localGeneration: number;
  dirty: boolean;
  baseSha256: string | null;
  sizeBytes: number;
  eol: EolKind;
  baseEol: EolKind;
  mixedEol: boolean;
  baseMixedEol: boolean;
};

function bufferIsDirty(buffer: FileBuffer): boolean {
  const replica = editorReplica(buffer.documentId);
  if (buffer.content.state === "suspended") return buffer.dirty;
  return (replica?.dirty ?? (filesBufferText(buffer) !== filesBufferBase(buffer)))
    || buffer.eol !== buffer.baseEol || buffer.mixedEol !== buffer.baseMixedEol;
}

export function markFilesBufferLoading(projectId: string, key: FileBufferKey): void {
  setFilesStore(projectId, (state) => {
    const buf = state.byKey[key];
    if (!buf) return;
    buf.loading = true;
    buf.editorOpening = undefined;
    buf.loadError = null;
  });
}

/** Records a worker workspace lifecycle fault while preserving last-loaded bytes. */
export function applyFilesBufferWorkerFault(
  projectId: string,
  key: FileBufferKey,
  fault: WorkerFault,
  fallbackMessage: string,
): void {
  setFilesStore(projectId, (state) => {
    const buf = state.byKey[key];
    if (!buf) return;
    buf.loading = false;
    buf.workerFault = fault;
    if (filesBufferNeedsBody(buf)) {
      buf.loadError = fallbackMessage;
    } else {
      buf.loadError = null;
    }
    settleBufferPresentation(state, key);
  });
}

/** Updates a worker buffer's expected incarnation and clears its fault before reloading. */
export function setFilesBufferWorkerIncarnation(
  projectId: string,
  key: FileBufferKey,
  incarnation: string | undefined,
): void {
  setFilesStore(projectId, (state) => {
    const buf = state.byKey[key];
    if (!buf) return;
    buf.incarnation = incarnation?.trim() || undefined;
    buf.workerFault = null;
    buf.loadError = null;
    buf.workerChange = undefined;
    buf.workerRenamedFrom = undefined;
    buf.workerChangesUnavailable = undefined;
    buf.workerChangeKnown = undefined;
  });
}

/** A superseded read settles without replacing the current draft. */
export function finishFilesBufferLoad(projectId: string, key: FileBufferKey): void {
  setFilesStore(projectId, (state) => {
    const buffer = state.byKey[key];
    if (!buffer) return;
    buffer.loading = false;
    buffer.condenseContext = false;
    settleBufferPresentation(state, key);
  });
}

/** A background read cannot replace a newer edit or a reopened buffer. */
export function applyFilesBufferRefresh(
  projectId: string, key: FileBufferKey, expectedBuffer: FileBuffer,
  expectedRevision: number, res: ProjectSourceReadResponse,
): boolean {
  flushFilesDraftSyncFor(projectId, key);
  const current = projectFilesState(projectId).byKey[key];
  if (
    current !== expectedBuffer || current.dirty || filesBufferNeedsBody(current) ||
    current.editRevision !== expectedRevision
  ) return false;
  applyFilesBufferLoad(projectId, key, res);
  return true;
}

export function applyFilesBufferLoad(
  projectId: string, key: FileBufferKey, res: ProjectSourceReadResponse, document?: LoadedDocumentText,
): FileBufferKey {
  flushFilesDraftSyncFor(projectId, key);
  const held = projectFilesState(projectId).byKey[key];
  const fileId = res.file_id?.trim() ?? "";
  // Worker workspace buffers keep their workspaceKey identity so they never collide with project file IDs.
  const stableKey = held && !held.workspaceKey && fileId ? fileBufferKey(held.rootId, res.path, held.jobId, fileId) : key;
  let reuseLoadedBuffer = false;
  if (stableKey !== key) {
    cancelFilesDraftSyncFor(projectId, key);
    invalidateFilesEditorViewDoc(projectId, key);
    setFilesStore(projectId, (state) => {
      const provisional = state.byKey[key];
      if (!provisional) return;
      const existing = state.byKey[stableKey];
      if (existing) {
        // A duplicate read cannot replace an already loaded editing session.
        reuseLoadedBuffer = existing.dirty || !existing.loading;
        state.order = state.order.filter((entry) => entry !== key);
        delete state.byKey[key];
        if (state.activeKey === key) state.activeKey = stableKey;
        if (state.pendingKey === key) state.pendingKey = stableKey;
        if (reuseLoadedBuffer) settleBufferPresentation(state, stableKey);
        return;
      }
      state.byKey[stableKey] = { ...provisional, key: stableKey, fileId };
      delete state.byKey[key];
      state.order = state.order.map((entry) => entry === key ? stableKey : entry);
      if (state.activeKey === key) state.activeKey = stableKey;
      if (state.pendingKey === key) state.pendingKey = stableKey;
    });
  }
  key = stableKey;
  if (reuseLoadedBuffer) return key;
  const kind = bufferKindFromSourceRead(res);
  const { text, eol, mixed } = kind !== "text"
    ? { text: "", eol: defaultEol(), mixed: false }
    : document ?? normalizeEolForEditor(res.content);
  const detectedIndent = kind === "text" ? detectIndent(text) : undefined;
  setFilesStore(projectId, (state) => {
    const buf = state.byKey[key];
    if (!buf) return;
    buf.loading = false;
    settleBufferPresentation(state, key);
    buf.fileId = fileId || null;
    if (document?.workspaceId || res.workspace_id) {
      buf.workspaceId = document?.workspaceId || res.workspace_id || buf.workspaceId;
    }
    if (document?.branchId !== undefined) {
      buf.branchId = document.branchId;
      buf.worktreeId = worktreeIdFromBranchId(document.branchId) ?? buf.worktreeId;
    }
    if (document?.checkoutUnavailable !== undefined) {
      buf.checkoutUnavailable = document.checkoutUnavailable;
    }
    buf.deleted = res.deleted;
    buf.absent = document?.absent === true;
    buf.sourcePresent = res.deleted == null && !buf.absent && !buf.checkoutUnavailable;
    if (res.deleted || kind !== "text") {
      buf.documentId = null;
      buf.documentRevision = null;
      buf.condenseContext = false;
    }
    buf.loadError = null;
    buf.kind = kind;
    buf.mime = res.mime?.trim() || null;
    buf.language = res.language ? { path: res.path, name: res.language } : undefined;
    buf.mtime = res.modified_at?.trim() || null;
    buf.overLimit = res.over_limit;
    buf.encoding = res.encoding ?? null;
    buf.writable = buf.workspaceKey ? false : res.writable;
    if (buf.workspaceKey && res.incarnation?.trim()) {
      buf.incarnation = res.incarnation.trim();
    }
    buf.workerFault = null;
    buf.editorOpening = kind === "text" && !res.over_limit && res.encoding && res.writable !== false && !isWorkerFileBuffer(buf) && !res.deleted
      ? { status: "opening" } : undefined;
    buf.unsupportedEncodingDetected = null;
    buf.content = { state: "source", text, base: text };
    buf.eol = eol;
    buf.baseEol = eol;
    buf.mixedEol = mixed;
    buf.baseMixedEol = mixed;
    buf.detectedIndent = detectedIndent;
    buf.indentOverride = undefined;
    buf.editorConfig = undefined;
    buf.baseSha256 = res.sha256?.trim() || null;
    buf.sizeBytes = res.size_bytes;
    buf.dirty = document ? buf.dirty || document.dirty : false;
    buf.editRevision += 1;
    buf.diverged = false;
    buf.heldAgentVersionId = null;
  });
  return key;
}

/** Apply a 415 unsupported_encoding refusal as an info-card buffer. */
export function applyFilesBufferUnsupportedEncoding(
  projectId: string, key: FileBufferKey, detected: string,
): void {
  setFilesStore(projectId, (state) => {
    const buf = state.byKey[key];
    if (!buf) return;
    buf.loading = false;
    buf.condenseContext = false;
    settleBufferPresentation(state, key);
    buf.loadError = null;
    buf.kind = "info";
    buf.deleted = undefined;
    buf.sourcePresent = true;
    buf.mime = null;
    buf.mtime = null;
    buf.encoding = null;
    buf.writable = false;
    buf.sizeBytes = 0;
    buf.overLimit = false;
    buf.unsupportedEncodingDetected = detected.trim() || "unknown";
    buf.content = { state: "source", text: "", base: "" };
    buf.baseSha256 = null;
    buf.dirty = false;
    buf.editRevision += 1;
    buf.diverged = false;
    buf.heldAgentVersionId = null;
  });
}

/** Session indent settings leave existing whitespace unchanged. */
export function setFilesBufferIndentOverride(
  projectId: string, key: FileBufferKey, indent: IndentInfo | undefined,
): void {
  setFilesStore(projectId, (state) => {
    const buf = state.byKey[key];
    if (buf) buf.indentOverride = indent;
  });
}

/** Undefined clears the path's resolved formatting settings. */
export function setFilesBufferFormatSettings(
  projectId: string, key: FileBufferKey, sources: FormatSources | undefined,
): void {
  setFilesStore(projectId, (state) => {
    const buf = state.byKey[key];
    if (!buf) return;
    buf.formatSources = sources;
    buf.editorConfig = sources ? editorConfigPropsFromHost(editorConfigSettings(sources)) : undefined;
  });
}

/** Select the representation used at the next save; choosing normalizes mixed EOLs. */
export function setFilesBufferEol(projectId: string, key: FileBufferKey, eol: EolKind): void {
  setFilesStore(projectId, (state) => {
    const buf = state.byKey[key];
    if (!buf || (buf.eol === eol && !buf.mixedEol)) return;
    buf.eol = eol;
    buf.mixedEol = false;
    buf.editRevision += 1;
    buf.dirty = bufferIsDirty(buf);
    if (buf.dirty) buf.preview = false;
  });
}

export function applyFilesBufferLoadError(projectId: string, key: FileBufferKey, message: string): void {
  setFilesStore(projectId, (state) => {
    const buf = state.byKey[key];
    if (!buf) return;
    buf.loading = false;
    buf.condenseContext = false;
    settleBufferPresentation(state, key);
    buf.loadError = message;
  });
}

export function setFilesBufferDocumentOpening(
  projectId: string, key: FileBufferKey, opening: FileDocumentOpening | undefined,
): void {
  setFilesStore(projectId, (state) => {
    const buffer = state.byKey[key];
    if (!buffer) return;
    const previous = buffer.editorOpening;
    if (
      previous?.status === opening?.status && previous?.editingBlock === opening?.editingBlock &&
      (previous && "message" in previous ? previous.message : undefined) ===
        (opening && "message" in opening ? opening.message : undefined)
    ) return;
    buffer.editorOpening = opening;
    if (opening?.editingBlock) buffer.editorEditingBlock = opening.editingBlock;
    else if (opening?.status === "opening") buffer.editorEditingBlock = null;
  });
}

export function applyFilesBufferDraft(projectId: string, key: FileBufferKey, draft: string): void {
  // The live editor may be ahead of its debounced store write.
  const liveDoc = getFilesEditorViewDoc(projectId, key);
  if (liveDoc != null && liveDoc !== draft) invalidateFilesEditorViewDoc(projectId, key);
  setFilesStore(projectId, (state) => {
    const buf = state.byKey[key];
    if (!buf || buf.kind !== "text") return;
    if (filesBufferText(buf) !== draft) {
      if (buf.content.state === "source") buf.content = { ...buf.content, text: draft };
      buf.editRevision += 1;
    }
    buf.dirty = bufferIsDirty(buf);
    if (buf.dirty) buf.preview = false;
  });
}

/** Publishes resident metadata without retaining another text representation. */
export function applyFilesBufferEditorDocument(
  projectId: string, key: FileBufferKey, document: EditorDocumentContent,
): void {
  invalidateFilesEditorViewDoc(projectId, key);
  setFilesStore(projectId, (state) => {
    const buf = state.byKey[key];
    if (!buf || buf.kind !== "text" || buf.deleted) return;
    const changed =
      buf.content.state !== "document" || buf.content.generation !== document.localGeneration ||
      buf.baseSha256 !== document.baseSha256 || buf.encoding !== document.encoding ||
      buf.eol !== document.eol || buf.baseEol !== document.baseEol ||
      buf.mixedEol !== document.mixedEol || buf.baseMixedEol !== document.baseMixedEol;
    buf.fileId = document.fileId;
    buf.editorOpening = undefined;
    buf.editorResolving = document.resolving ?? false;
    buf.editorEditingBlock = document.editingBlock ?? null;
    buf.editorRefusal = document.refusal ?? null;
    buf.editorParticipants = document.participants ?? 1;
    buf.editorSynchronization = document.synchronization;
    buf.documentId = document.documentId;
    buf.documentRevision = document.revision;
    if (document.workspaceId) buf.workspaceId = document.workspaceId;
    if (document.branchId !== undefined) {
      buf.branchId = document.branchId;
      buf.worktreeId = worktreeIdFromBranchId(document.branchId) ?? buf.worktreeId;
    }
    if (document.checkoutUnavailable !== undefined) {
      buf.checkoutUnavailable = document.checkoutUnavailable;
    }
    buf.diverged = document.diverged;
    buf.absent = document.absent;
    buf.sourcePresent = !document.absent && !buf.checkoutUnavailable;
    buf.heldAgentVersionId = document.heldAgentVersionId;
    buf.content = { state: "document", generation: document.localGeneration };
    buf.baseSha256 = document.baseSha256;
    buf.encoding = document.encoding;
    buf.sizeBytes = document.sizeBytes;
    buf.eol = document.eol;
    buf.baseEol = document.baseEol;
    buf.mixedEol = document.mixedEol;
    buf.baseMixedEol = document.baseMixedEol;
    if (changed) buf.editRevision += 1;
    buf.dirty = document.dirty;
    if (buf.dirty) buf.preview = false;
  });
}

/** Marks the buffer dirty before the debounced draft update. */
export function markFilesBufferTyping(projectId: string, key: FileBufferKey): void {
  setFilesStore(projectId, (state) => {
    const buf = state.byKey[key];
    if (!buf || buf.kind !== "text") return;
    retainEditorDocument(buf);
    // Revision moves when the draft materializes.
    if (buf.dirty && !buf.preview) return;
    if (buf.preview) buf.preview = false;
    buf.dirty = true;
    buf.editRevision += 1;
  });
}

export function applyFilesBufferSaved(
  projectId: string, key: FileBufferKey,
  saved: {
    content: string; sha256: string; sizeBytes: number; eol: EolKind;
    editRevision: number; fileId: string; documentId: string; documentRevision: number;
  },
): void {
  flushFilesDraftSyncFor(projectId, key);
  setFilesStore(projectId, (state) => {
    const buf = state.byKey[key];
    if (!buf || (buf.documentRevision != null && saved.documentRevision < buf.documentRevision)) return;
    const unchangedSinceSave = buf.editRevision === saved.editRevision;
    if (buf.content.state === "source") buf.content = { ...buf.content, base: saved.content };
    buf.baseEol = saved.eol;
    buf.baseMixedEol = false;
    if (unchangedSinceSave) {
      if (buf.content.state === "source") buf.content = { ...buf.content, text: saved.content };
      buf.eol = saved.eol;
      buf.mixedEol = false;
    }
    buf.baseSha256 = saved.sha256;
    buf.fileId = saved.fileId;
    buf.documentId = saved.documentId;
    buf.documentRevision = saved.documentRevision;
    buf.sizeBytes = saved.sizeBytes;
    buf.dirty = editorReplica(buf.documentId)?.dirty ?? bufferIsDirty(buf);
    buf.diverged = false;
    // Saving settles the retained agent edit.
    buf.heldAgentVersionId = null;
    buf.closeError = null;
    if (buf.preview) buf.preview = false;
  });
}

export function discardFilesBufferDraft(projectId: string, key: FileBufferKey): void {
  flushFilesDraftSyncFor(projectId, key);
  invalidateFilesEditorViewDoc(projectId, key);
  setFilesStore(projectId, (state) => {
    const buf = state.byKey[key];
    if (!buf) return;
    const changed = filesBufferText(buf) !== filesBufferBase(buf) ||
      buf.eol !== buf.baseEol || buf.mixedEol !== buf.baseMixedEol;
    if (buf.content.state === "source") buf.content = { ...buf.content, text: buf.content.base };
    buf.eol = buf.baseEol;
    buf.mixedEol = buf.baseMixedEol;
    if (changed) buf.editRevision += 1;
    buf.dirty = bufferIsDirty(buf);
    buf.diverged = false;
    // History retains the discarded agent edit.
    buf.heldAgentVersionId = null;
  });
}

export function setFilesBufferCapacityError(projectId: string, key: string, message: string): void {
  setFilesStore(projectId, state => {
    const buffer = state.byKey[key];
    if (!buffer) return;
    buffer.editorEditingBlock = "capacity";
    buffer.loadError = message;
    buffer.loading = false;
  });
}
