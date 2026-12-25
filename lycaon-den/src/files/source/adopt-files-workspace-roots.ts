// Owns each project root's last published path, branch, repository, and worktree.
import { isWorkerFileBuffer } from "../documents/project-files-buffer-kind.ts";
import type { SourceWorkspace } from "../../api/types.ts";
import { ensureProject, setFilesStore, type WorkspaceRootCheckout } from "../documents/files-buffer-state.ts";

/** Records each root's checkout from the published workspace while keeping open tabs bound to their own checkouts. */
export function adoptFilesWorkspaceRoots(projectId: string, workspace: SourceWorkspace): void {
  const pid = projectId.trim();
  ensureProject(pid);
  const rootCheckouts: Record<string, WorkspaceRootCheckout> = {};
  for (const root of workspace.roots) {
    rootCheckouts[root.id.trim()] = {
      path: root.path,
      branchId: root.branch_id?.trim() ?? "",
      repoId: root.repo_id?.trim() || undefined,
      worktreeId: root.worktree_id?.trim() || undefined,
    };
  }
  setFilesStore(pid, (state) => {
    state.rootCheckouts = rootCheckouts;
    for (const key of state.order) {
      const buf = state.byKey[key];
      if (!buf || buf.source || isWorkerFileBuffer(buf)) continue;
      const root = rootCheckouts[buf.rootId];
      if (!root) continue;
      if (buf.branchId === undefined && !buf.documentId && !buf.fileId) {
        buf.branchId = root.branchId;
        buf.worktreeId = root.worktreeId;
        buf.workspaceId = workspace.workspace_id;
      }
    }
  });
}
