import { isWorkerFileBuffer } from "../documents/project-files-buffer-kind.ts";

import { flushFilesDraftSyncFor } from "../documents/files-draft-sync.ts";
import { rekeyFilesEditorHostsUnderPath } from "../editor/files-editor-host.ts";
import { closeReplacedFilesBuffer, retargetFilesBufferStoreUnderPath } from "../documents/project-files-buffer-lifecycle.ts";
import { bufferKeyAtAddress, projectFilesState } from "../documents/files-buffer-state.ts";
import { rekeySessionFidelityUnderPath } from "../editor/editor-session-fidelity.ts";
import { retargetProjectJumpHistory } from "../components/project-files-jump-bridge.ts";
import { retargetPathUnderPath } from "../components/project-files-model.ts";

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
  staying: readonly string[] = [],
): void {
  const state = projectFilesState(projectId);
  const arriving = new Map<string, string>();
  for (const key of state.order) {
    const buffer = state.byKey[key];
    if (buffer?.rootId !== rootId || buffer.source || isWorkerFileBuffer(buffer)) continue;
    const nextPath = retargetPathUnderPath(buffer.path, fromPath, toPath, staying);
    if (nextPath == null) continue;
    flushFilesDraftSyncFor(projectId, key);
    arriving.set(key, nextPath);
  }
  // The arriving file has its own tab, so the one that shows its new place gives way.
  for (const [key, nextPath] of arriving) {
    const replaced = bufferKeyAtAddress(state, toRootId, nextPath, undefined, toRootId === rootId ? state.byKey[key]?.branchId : undefined);
    if (replaced && !arriving.has(replaced)) void closeReplacedFilesBuffer(projectId, replaced);
  }
  rekeyFilesEditorHostsUnderPath(projectId, rootId, fromPath, toPath, toRootId, staying);
  rekeySessionFidelityUnderPath(rootId, fromPath, toPath, toRootId, staying);
  retargetFilesBufferStoreUnderPath(projectId, rootId, fromPath, toPath, toRootId, staying);
  retargetProjectJumpHistory(projectId, rootId, fromPath, toPath, toRootId, staying);
}
