import type { LycaonClient } from "../api/client.ts";
import { applyFilesBufferRefresh } from "../files/documents/project-files-buffer-io.ts";
import { filesBufferKeyAtAddress } from "../files/documents/files-buffer-state.ts";
import { filesBufferNeedsBody, projectFilesState } from "../files/documents/files-buffer-state.ts";
import { bufferCheckoutWorktreeId } from "../files/source/files-checkout-scope.ts";

/** Refresh admitted clean buffers after replace-apply writes. */
export async function refreshBuffersAfterReplace(
  client: LycaonClient | null,
  projectId: string,
  applied: readonly { root_id: string; path: string }[],
): Promise<void> {
  if (!client || !projectId.trim() || applied.length === 0) return;
  const state = projectFilesState(projectId);
  for (const file of applied) {
    // Search replacement writes to the project folder checkout (trunk), never a secondary worktree.
    const key = filesBufferKeyAtAddress(
      projectId,
      file.root_id,
      file.path,
      undefined,
      "",
    );
    if (!key) continue;
    const buf = state.byKey[key];
    if (!buf || buf.dirty || filesBufferNeedsBody(buf)) continue;
    const revision = buf.editRevision;
    const worktreeId = bufferCheckoutWorktreeId(projectId, buf);
    try {
      const res = await client.getProjectSource(projectId, file.path, {
        rootId: file.root_id,
        ...(worktreeId !== undefined ? { worktreeId } : {}),
      });
      applyFilesBufferRefresh(projectId, key, buf, revision, res);
    } catch {
      // Leave the existing buffer unchanged.
    }
  }
}
