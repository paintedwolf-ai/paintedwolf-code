import { isWorkerFileBuffer } from "../documents/project-files-buffer-kind.ts";

import { flushFilesDraftSyncFor } from "../documents/files-draft-sync.ts";
import { rekeyFilesEditorHostsUnderPath } from "../editor/files-editor-host.ts";
import { retargetFilesBufferStoreUnderPath } from "../documents/project-files-buffer-lifecycle.ts";
import { projectFilesState } from "../documents/files-buffer-state.ts";
import { rekeySessionFidelityUnderPath } from "../editor/editor-session-fidelity.ts";
import { retargetProjectJumpHistory } from "../components/project-files-jump-bridge.ts";
import { retargetPathUnderPath } from "../components/project-files-model.ts";
import { linkedCheckoutWorktreeId } from "../source/files-checkout-scope.ts";

/**
 * Retarget every open-file address in one reactive update, except the paths the
 * host kept in place.
 */
export function retargetOpenFilesUnderPath(
  projectId: string,
  rootId: string,
  fromPath: string,
  toPath: string,
  toRootId = rootId,
  worktreeId?: string,
  staying: readonly string[] = [],
): void {
  const scopedWorktree = worktreeId?.trim() || undefined;
  const state = projectFilesState(projectId);
  for (const key of state.order) {
    const buffer = state.byKey[key];
    if (
      buffer?.rootId === rootId &&
      linkedCheckoutWorktreeId(buffer) === scopedWorktree &&
      !buffer.source &&
      !isWorkerFileBuffer(buffer) &&
      retargetPathUnderPath(buffer.path, fromPath, toPath, staying) != null
    ) {
      flushFilesDraftSyncFor(projectId, key);
    }
  }
  rekeyFilesEditorHostsUnderPath(projectId, rootId, fromPath, toPath, toRootId, scopedWorktree, staying);
  if (!scopedWorktree) {
    rekeySessionFidelityUnderPath(rootId, fromPath, toPath, toRootId, staying);
  }
  retargetFilesBufferStoreUnderPath(projectId, rootId, fromPath, toPath, toRootId, scopedWorktree, staying);
  retargetProjectJumpHistory(projectId, rootId, fromPath, toPath, toRootId, scopedWorktree, staying);
}
