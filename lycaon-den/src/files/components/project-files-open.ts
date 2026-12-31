import { isWorkerFileBuffer } from "../documents/project-files-buffer-kind.ts";
import type { OpenSourceRequest } from "../../platform/navigation/open-source.ts";
import { markFilesBufferLoading } from "../documents/project-files-buffer-io.ts";
import { openFilesBuffer } from "../documents/project-files-buffer-lifecycle.ts";
import { projectFilesState, type FileBuffer } from "../documents/files-buffer-state.ts";
import { pushProjectJump } from "./project-files-jump-bridge.ts";
import { setSelectedFileVersion } from "../history/files-version-selection.ts";
import { leaveWalk } from "../walk/walk-store.ts";
import { retargetOpenFilesUnderPath } from "../commands/project-files-retarget.ts";
import { fileBufferKey, type FileBufferKey } from "./project-files-model.ts";
import { flushFilesDraftSyncFor } from "../documents/files-draft-sync.ts";
import { findInventoryWorktree } from "../../components/git/worktree-inventory.ts";
import { worktreeEntryLabel } from "../../components/git/git-worktree-inspection.ts";
import { branchIdForWorktree, linkedCheckoutWorktreeId } from "../source/files-checkout-scope.ts";

/** Walk state outlives the stage, so opening a working file leaves Walk. */
export function openSourceInFilesStage(args: {
  request: OpenSourceRequest;
  rootLabelFor: (rootId: string) => string;
  navigate: () => void;
}): void {
  const { request, rootLabelFor, navigate } = args;
  const projectId = request.projectId.trim();
  if (!projectId) return;
  const jobId = request.jobId?.trim() || undefined;

  leaveWalk(projectId);
  const requestBranchId = request.branchId ?? (request.worktreeId ? branchIdForWorktree(projectId, request.rootId, request.worktreeId) : undefined);
  if (request.fileId && !isWorkerFileBuffer(request) && !linkedCheckoutWorktreeId({ branchId: requestBranchId })) {
    const key = fileBufferKey(request.rootId, request.path, undefined, request.fileId);
    const current = projectFilesState(projectId).byKey[key];
    if (current && !linkedCheckoutWorktreeId(current) && (current.rootId !== request.rootId || current.path !== request.path)) {
      retargetOpenFilesUnderPath(projectId, current.rootId, current.path, request.path, request.rootId);
    }
  }
  const checkoutEntry = findInventoryWorktree(projectId, request.worktreeId)?.entry;
  const checkoutLabel = checkoutEntry ? worktreeEntryLabel(checkoutEntry) : undefined;
  const bufferKey = openFilesBuffer(projectId, {
    rootId: request.rootId,
    fileId: request.fileId,
    rootLabel: rootLabelFor(request.rootId),
    path: request.path,
    intent: request.intent,
    jobId,
    workspaceKey: request.workspaceKey,
    workerLabel: request.workerLabel,
    incarnation: request.expectedIncarnation,
    worktreeId: request.worktreeId,
    branchId: request.branchId,
    checkoutLabel,
    revealLine: request.line,
    revealColumn: request.column,
    revealEndLine: request.endLine,
    revealFocus: request.focus,
  });
  setSelectedFileVersion(projectId, bufferKey, null);
  flushFilesDraftSyncFor(projectId, bufferKey);
  // A reopen rechecks the path, which may have been deleted or recreated; a draft is kept.
  const buffer = projectFilesState(projectId).byKey[bufferKey];
  if (buffer && !buffer.loading && !buffer.dirty) markFilesBufferLoading(projectId, bufferKey);

  pushProjectJump(projectId, {
    bufferKey,
    rootId: request.rootId,
    path: request.path,
    ...(jobId ? { jobId } : {}),
    workspaceKey: request.workspaceKey,
    line: request.line ?? 1,
  });
  navigate();
}

/** Jumps to a symbol line while preserving the buffer's checkout and worker scope. */
export function openSymbolJumpBuffer(
  projectId: string,
  bufferKey: FileBufferKey,
  buf: Pick<FileBuffer, "rootId" | "rootLabel" | "path" | "jobId" | "workspaceKey" | "branchId" | "worktreeId">,
  line: number,
): FileBufferKey {
  pushProjectJump(projectId, {
    bufferKey,
    rootId: buf.rootId,
    path: buf.path,
    ...(buf.jobId ? { jobId: buf.jobId } : {}),
    workspaceKey: buf.workspaceKey,
    line,
  });
  return openFilesBuffer(projectId, {
    rootId: buf.rootId,
    rootLabel: buf.rootLabel,
    path: buf.path,
    jobId: buf.jobId,
    ...(buf.workspaceKey ? { workspaceKey: buf.workspaceKey } : {}),
    ...(buf.branchId !== undefined ? { branchId: buf.branchId } : {}),
    ...(buf.worktreeId ? { worktreeId: buf.worktreeId } : {}),
    intent: "permanent",
    revealLine: line,
  });
}
