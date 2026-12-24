import { clientIdentity } from "../../platform/connection/client-identity.ts";
import { documentOutbox } from "./document-outbox.ts";
/** Hot exit persists tab presentation. */
import { openFilesBuffer } from "./project-files-buffer-lifecycle.ts";
import { setFilesActiveBuffer } from "./project-files-buffers.ts";
import { openFilesProjectIds, projectFilesState } from "./files-buffer-state.ts";
import { isWorkerFileBuffer, isComposedBufferKind } from "./project-files-buffer-kind.ts";
import { flushFilesDraftSync } from "./files-draft-sync.ts";
import { fileBufferKey, type FileBufferKey } from "../components/project-files-model.ts";
import type { DenFilesHotExitBuffer, DenFilesHotExitProject } from "../../../shared/app-state-types.ts";
import { getAppStateSnapshot, persistAppState } from "../../store/app-state-snapshot.ts";
import type { ProjectRoot } from "../../api/types.ts";
import { getFilesEditorView } from "../editor/files-editor-host.ts";
import { captureBufferViewState, takeSessionFidelityPatch, scheduleSessionFidelityPersist } from "../editor/editor-session-fidelity.ts";
import { preserveEditorDocumentOperations, preserveEditorDocumentDraft } from "./editor-document.ts";
import { explicitSourceEncoding } from "../source/files-source-read.ts";

const PERSIST_DEBOUNCE_MS = 1000;
let persistTimer: ReturnType<typeof setTimeout> | undefined;
const dirtyProjects = new Set<string>();
const suppressWrite = new Set<string>();

export function suppressFilesHotExitWrite(projectId: string): void {
  const id = projectId.trim();
  if (!id) return;
  suppressWrite.add(id);
  dirtyProjects.delete(id);
}
export function clearFilesHotExitSuppress(projectId: string): void { suppressWrite.delete(projectId.trim()); }

function snapshotProject(projectId: string): DenFilesHotExitProject | null {
  const state = projectFilesState(projectId);
  const buffers = state.order.flatMap((key): DenFilesHotExitBuffer[] => {
    const buf = state.byKey[key];
    if (!buf || buf.source || isWorkerFileBuffer(buf) || isComposedBufferKind(buf.kind)) return [];
    return [{ ...(buf.documentId ? { documentId: buf.documentId, clientId: clientIdentity() } : {}), rootId: buf.rootId, path: buf.path, kind: buf.kind, rootLabel: buf.rootLabel,
      ...(buf.branchId ? { branchId: buf.branchId } : {}),
      ...(buf.worktreeId ? { checkoutId: buf.worktreeId } : {}),
      ...(buf.checkoutLabel ? { checkoutLabel: buf.checkoutLabel } : {}),
      ...(buf.pinned ? { pinned: true } : {}),
      ...(explicitSourceEncoding(buf.encoding) ? { decodeAs: explicitSourceEncoding(buf.encoding) } : {}),
      ...(buf.preview ? { preview: true } : {}) }];
  });
  if (!buffers.length) return null;
  const aimedKey = state.pendingKey ?? state.activeKey;
  const active = aimedKey == null ? undefined : state.byKey[aimedKey];
  const activeIndex = Boolean(active?.source) || isWorkerFileBuffer(active) || (active && isComposedBufferKind(active.kind))
    ? -1
    : buffers.findIndex(
      (row) => active?.documentId
        ? row.documentId === active.documentId
        : row.rootId === active?.rootId && row.path === active.path && (row.branchId ?? "") === (active?.branchId ?? ""),
    );
  return { buffers, ...(activeIndex >= 0 ? { activeIndex } : {}) };
}

export function scheduleFilesHotExitPersist(projectId: string): void {
  if (suppressWrite.has(projectId)) return;
  dirtyProjects.add(projectId);
  clearTimeout(persistTimer);
  persistTimer = setTimeout(() => {
    persistTimer = undefined;
    void flushFilesHotExitToDisk().catch(() => {
      if (dirtyProjects.size) scheduleFilesHotExitPersist([...dirtyProjects][0]!);
    });
  }, PERSIST_DEBOUNCE_MS);
}

export async function flushFilesHotExitToDisk(): Promise<void> {
  clearTimeout(persistTimer);
  persistTimer = undefined;
  flushFilesDraftSync();
  for (const projectId of openFilesProjectIds()) {
    for (const buffer of Object.values(projectFilesState(projectId).byKey)) {
      if (!buffer.dirty || buffer.source || isWorkerFileBuffer(buffer) || buffer.kind !== "text") continue;
      if (!(await preserveEditorDocumentDraft(buffer))) {
        throw new Error(`Couldn't preserve the unsaved draft for ${buffer.path}.`);
      }
    }
  }
  await preserveEditorDocumentOperations();
  const projects = [...dirtyProjects].filter((id) => !suppressWrite.has(id));
  for (const projectId of projects) dirtyProjects.delete(projectId);
  for (const projectId of projects) {
    const state = projectFilesState(projectId);
    for (const key of state.order) {
      const buf = state.byKey[key];
      if (buf?.kind === "text" && !buf.source && !isWorkerFileBuffer(buf)) captureBufferViewState(buf, getFilesEditorView(projectId, key));
    }
  }
  const byProject = { ...(getAppStateSnapshot().filesHotExit?.byProject ?? {}) };
  let hotExitChanged = false;
  for (const projectId of projects) {
    hotExitChanged = true;
    const entry = snapshotProject(projectId);
    if (entry) byProject[projectId] = entry;
    else delete byProject[projectId];
  }
  const fidelity = takeSessionFidelityPatch();
  if (!hotExitChanged && !fidelity) return;
  try {
    await persistAppState({
      ...(hotExitChanged
        ? {
            filesHotExit: Object.keys(byProject).length
              ? { byProject }
              : undefined,
          }
        : {}),
      ...(fidelity ?? {}),
    });
  } catch (error) {
    for (const projectId of projects) dirtyProjects.add(projectId);
    if (fidelity) scheduleSessionFidelityPersist();
    throw error;
  }
  // Releases this window's undo references that neither the committed inventory nor an open tab names.
  for (const projectId of projects) {
    const committed = new Set(byProject[projectId]?.buffers.map(buffer => buffer.documentId));
    const open = (documentId: string) =>
      Object.values(projectFilesState(projectId).byKey).some(buffer => buffer.documentId === documentId);
    for (const entry of await documentOutbox().list(projectId)) {
      if (entry.retainedClients?.includes(clientIdentity()) && !committed.has(entry.documentId) && !open(entry.documentId)) {
        await documentOutbox().commit([], [], { document: entry, clientId: clientIdentity(), retained: false });
      }
    }
  }
  // Typing can continue while the presentation snapshot is being written.
  await preserveEditorDocumentOperations();
}

export function syncFilesHotExitFromSnapshot(): void { clearTimeout(persistTimer); persistTimer = undefined; dirtyProjects.clear(); suppressWrite.clear(); }
export function restoreFilesHotExitForProject(projectId: string, roots: ProjectRoot[]): void {
  if (projectFilesState(projectId).order.length) return;
  const entry = getAppStateSnapshot().filesHotExit?.byProject?.[projectId];
  if (!entry?.buffers?.length) return;
  let activeKey: FileBufferKey | null = null;
  for (const [index, row] of entry.buffers.entries()) {
    const root = roots.find((item) => item.id === row.rootId);
    // Explicit file opens take precedence over restored tabs.
    const key = openFilesBuffer(projectId, { rootId: row.rootId, rootLabel: root?.label ?? row.rootLabel ?? row.rootId,
      path: row.path, intent: row.preview ? "transient" : "permanent",
      documentId: row.documentId, kind: row.kind, decodeAs: row.decodeAs, pinned: row.pinned === true, preview: row.preview === true,
      branchId: row.branchId, worktreeId: row.checkoutId, checkoutLabel: row.checkoutLabel,
      origin: "presentation" });
    if (entry.activeIndex === index) activeKey = key;
  }
  const firstOrderKey = projectFilesState(projectId).order[0];
  const first = entry.buffers[0];
  if (!activeKey) activeKey = firstOrderKey ?? (first ? fileBufferKey(first.rootId, first.path, undefined, undefined, first.branchId) : null);
  if (activeKey) setFilesActiveBuffer(projectId, activeKey, "presentation");
}
