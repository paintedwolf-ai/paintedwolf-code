import { isWorkerFileBuffer } from "../documents/project-files-buffer-kind.ts";

import { flushFilesDraftSyncFor } from "../documents/files-draft-sync.ts";
import { rekeyFilesEditorHostsUnderPath } from "../editor/files-editor-host.ts";
import { closeFilesBuffer, retargetFilesBufferStoreUnderPath } from "../documents/project-files-buffer-lifecycle.ts";
import { projectFilesState } from "../documents/files-buffer-state.ts";
import { rekeySessionFidelityUnderPath } from "../editor/editor-session-fidelity.ts";
import { retargetProjectJumpHistory } from "../components/project-files-jump-bridge.ts";
import { fileBufferKey, retargetPathUnderPath } from "../components/project-files-model.ts";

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
  const replaced: string[] = [];
  for (const key of state.order) {
    const buffer = state.byKey[key];
    if (buffer?.rootId !== rootId || buffer.source || isWorkerFileBuffer(buffer)) continue;
    const nextPath = retargetPathUnderPath(buffer.path, fromPath, toPath, staying);
    if (nextPath == null) continue;
    flushFilesDraftSyncFor(projectId, key);
    const nextKey = fileBufferKey(toRootId, nextPath, buffer.jobId, buffer.fileId ?? undefined);
    if (nextKey !== key && state.byKey[nextKey]) replaced.push(nextKey);
  }
  // The host ended the document that gave its place to the arriving file.
  for (const key of replaced) void closeFilesBuffer(projectId, key);
  rekeyFilesEditorHostsUnderPath(projectId, rootId, fromPath, toPath, toRootId, staying);
  rekeySessionFidelityUnderPath(rootId, fromPath, toPath, toRootId, staying);
  retargetFilesBufferStoreUnderPath(projectId, rootId, fromPath, toPath, toRootId, staying);
  retargetProjectJumpHistory(projectId, rootId, fromPath, toPath, toRootId, staying);
}
