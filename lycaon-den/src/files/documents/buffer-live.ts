import { isWorkerFileBuffer } from "./project-files-buffer-kind.ts";
import { isFormatConfigPath } from "../../components/source/editor/format-settings.ts";
import { refreshFileDocumentMetadata } from "./files-document-metadata.ts";
/** Apply source changes to open buffers. */

import type { SourceChange, SourceWorkspaceKind } from "../../api/types.ts";
import { SOURCE_CHANGE_OP, SOURCE_WORKSPACE_KIND } from "../../api/vocab.generated.ts";
import { closeFilesBuffer } from "./project-files-buffer-lifecycle.ts";
import { filesBufferNeedsBody, projectFilesState, type FileBuffer } from "./files-buffer-state.ts";
import { retargetOpenFilesUnderPath } from "../commands/project-files-retarget.ts";
import { workerWorkspaceDescriptor } from "../source/worker-workspaces.ts";

type BufferLiveHandlers = {
  /** Refresh a clean file buffer, including its presentation kind. */
  onCleanDiskChange: (buf: FileBuffer) => void;
  /** Reconcile a dirty buffer with disk. */
  onDirtyDiskChange: (buf: FileBuffer) => void;
  /** Confirm before closing dirty buffers deleted on disk. */
  onForeignDeleteDirty: (bufs: FileBuffer[], event: SourceChange) => void;
  /** Re-resolve open buffers when a root EditorConfig source changes. */
  onFormatConfigChange?: (rootId: string) => void;
};

const handlersByProject = new Map<string, BufferLiveHandlers>();
const pendingResync = new Set<string>();

export function setBufferLiveHandlers(
  projectId: string,
  handlers: BufferLiveHandlers | null,
): { isCurrent(): boolean; dispose(): void } {
  const id = projectId.trim();
  if (!id) return { isCurrent: () => false, dispose: () => {} };
  if (!handlers) handlersByProject.delete(id);
  else {
    handlersByProject.set(id, handlers);
    if (pendingResync.delete(id)) applyBufferSourceResync(id);
  }
  const isCurrent = () => handlersByProject.get(id) === handlers;
  return { isCurrent, dispose: () => {
    if (isCurrent()) handlersByProject.delete(id);
  } };
}

// Initial reads resolve loading buffers; settled buffers follow their own branch.
function reactsTo(
  projectId: string,
  buf: FileBuffer,
  workspaceKind: SourceWorkspaceKind,
  jobId: string,
  workspaceId?: string,
): boolean {
  if (buf.loading || buf.checkoutUnavailable) return false;
  if (workspaceKind === SOURCE_WORKSPACE_KIND.WORKER) {
    if (buf.workspaceKey) {
      if (workspaceId && buf.workspaceKey === workspaceId) return true;
      if (jobId) {
        if ((buf.jobId ?? "") === jobId) return true;
        const descriptor = workerWorkspaceDescriptor(projectId, buf.workspaceKey);
        if (descriptor?.binding_job_id === jobId) return true;
      }
      return false;
    }
    if (!jobId) return false;
    return (buf.jobId ?? "") === jobId;
  }
  if (isWorkerFileBuffer(buf)) return false;
  if (workspaceId && buf.workspaceId && buf.workspaceId !== workspaceId) return false;
  return true;
}

function underPath(
  projectId: string,
  rootId: string,
  path: string,
  workspaceKind: SourceWorkspaceKind,
  jobId: string,
  workspaceId?: string,
): FileBuffer[] {
  const state = projectFilesState(projectId);
  const out: FileBuffer[] = [];
  for (const key of state.order) {
    const buf = state.byKey[key];
    if (!buf || buf.rootId !== rootId || !reactsTo(projectId, buf, workspaceKind, jobId, workspaceId)) continue;
    if (path === "." || buf.path === path || buf.path.startsWith(`${path}/`)) {
      out.push(buf);
    }
  }
  return out;
}

/** Event gaps reconcile cold metadata and refresh admitted document bodies. */
export function applyBufferSourceResync(projectId: string): void {
  void refreshFileDocumentMetadata(projectId).catch(() => undefined);
  const handlers = handlersByProject.get(projectId);
  const state = projectFilesState(projectId);
  if (!handlers) {
    if (state.order.some((key) => {
      const buf = state.byKey[key];
      return buf && reactsTo(projectId, buf, "project", "");
    })) pendingResync.add(projectId);
    return;
  }
  const roots = new Set<string>();
  for (const key of state.order) {
    const buf = state.byKey[key];
    if (!buf || !reactsTo(projectId, buf, "project", "")) continue;
    roots.add(buf.rootId);
    if (filesBufferNeedsBody(buf)) continue;
    if (buf.dirty) handlers.onDirtyDiskChange(buf);
    else handlers.onCleanDiskChange(buf);
  }
  for (const rootId of roots) handlers.onFormatConfigChange?.(rootId);
}

const WAITING_PATH = "//moving/";

/**
 * Applies the changes of one host event to matching open buffers. Its renames
 * are one step, so files that trade places keep their own tabs: a rename onto a
 * path that another one leaves waits at a name no file can have.
 */
export function applyBufferSourceChanges(
  projectId: string,
  workspaceKind: SourceWorkspaceKind,
  changes: readonly SourceChange[],
  workspaceId?: string,
): void {
  const place = (rootId: string, path: string) => `${rootId.trim()}\0${path.trim()}`;
  const left = new Set(changes.flatMap((change) => change.op === SOURCE_CHANGE_OP.RENAME && change.from_path
    ? [place(change.from_root_id || change.root_id, change.from_path)] : []));
  const waiting: SourceChange[] = [];
  changes.forEach((change, index) => {
    if (change.op !== SOURCE_CHANGE_OP.RENAME || !left.has(place(change.root_id, change.path))) {
      applyBufferSourceChanged(projectId, workspaceKind, change, workspaceId);
      return;
    }
    const aside = `${WAITING_PATH}${index}`;
    applyBufferSourceChanged(projectId, workspaceKind, { ...change, path: aside }, workspaceId);
    waiting.push({ ...change, from_root_id: undefined, from_path: aside, staying_documents: undefined });
  });
  for (const change of waiting) applyBufferSourceChanged(projectId, workspaceKind, change, workspaceId);
}

/** Applies a source change to matching open buffers. */
export function applyBufferSourceChanged(
  projectId: string,
  workspaceKind: SourceWorkspaceKind,
  event: SourceChange,
  workspaceId?: string,
): void {
  const pid = projectId.trim();
  if (!pid) return;
  const rootId = event.root_id?.trim() || "";
  if (!rootId) return;
  const jobId = event.worker_id?.trim() || "";
  const wsId = workspaceId?.trim() || undefined;
  const handlers = handlersByProject.get(pid);
  if (
    workspaceKind === SOURCE_WORKSPACE_KIND.PROJECT &&
    isFormatConfigPath(pid, event.path)
  ) {
    handlers?.onFormatConfigChange?.(rootId);
  }

  const fromRootId = event.from_root_id?.trim() || rootId;
  if (workspaceKind === SOURCE_WORKSPACE_KIND.PROJECT && isFormatConfigPath(pid, event.from_path)) {
    if (fromRootId !== rootId || !isFormatConfigPath(pid, event.path)) {
      handlers?.onFormatConfigChange?.(fromRootId);
    }
  }

  // Worker buffers expose content updates only.
  if (workspaceKind === SOURCE_WORKSPACE_KIND.WORKER && event.op !== SOURCE_CHANGE_OP.WRITE && event.op !== SOURCE_CHANGE_OP.CREATE) return;

  if (event.op === SOURCE_CHANGE_OP.RENAME && event.from_path) {
    const from = event.from_path.trim();
    const to = event.path?.trim() || "";
    if (from && to) {
      if (workspaceKind === SOURCE_WORKSPACE_KIND.PROJECT) {
        if (!wsId || underPath(pid, fromRootId, from, workspaceKind, jobId, wsId).length > 0) {
          retargetOpenFilesUnderPath(pid, fromRootId, from, to, rootId, event.staying_documents);
        }
      }
    }
    return;
  }

  if (event.op === SOURCE_CHANGE_OP.DELETE) {
    const path = event.path?.trim() || "";
    if (!path) return;
    const bufs = underPath(pid, rootId, path, workspaceKind, jobId, wsId);
    const dirty = bufs.filter((b) => b.dirty);
    if (dirty.length > 0 && handlers) {
      handlers.onForeignDeleteDirty(dirty, event);
      return;
    }
    for (const buf of bufs) void closeFilesBuffer(pid, buf.key);
    return;
  }

  if (event.op !== SOURCE_CHANGE_OP.WRITE && event.op !== SOURCE_CHANGE_OP.CREATE) return;
  const path = event.path?.trim() || "";
  if (!path) return;

  for (const buf of underPath(pid, rootId, path, workspaceKind, jobId, wsId)) {
    if (filesBufferNeedsBody(buf)) continue;
    if (buf.dirty) {
      handlers?.onDirtyDiskChange(buf);
    } else {
      handlers?.onCleanDiskChange(buf);
    }
  }
}
