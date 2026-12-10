import { isWorkerFileBuffer } from "../documents/project-files-buffer-kind.ts";
import type { SourceWorkspace } from "../../api/types.ts";
import { ensureProject, setFilesStore } from "../documents/files-buffer-state.ts";
import { recordWorkspaceRootCheckouts } from "./files-checkout-scope.ts";

/** Updates active workspace root branches while keeping existing open tabs bound to their own checkouts. */
export function adoptFilesWorkspaceRoots(projectId: string, workspace: SourceWorkspace): void {
  const pid = projectId.trim();
  ensureProject(pid);
  const meta = recordWorkspaceRootCheckouts(pid, workspace.roots);
  const branches = Object.fromEntries(workspace.roots.map((root) => [root.id, root.branch_id ?? ""]));
  setFilesStore(pid, (state) => {
    state.rootBranches = branches;
    for (const key of state.order) {
      const buf = state.byKey[key];
      if (!buf || isWorkerFileBuffer(buf)) continue;
      const rootMeta = meta[buf.rootId];
      if (!rootMeta) continue;
      if (buf.branchId === undefined && !buf.documentId && !buf.fileId) {
        buf.branchId = rootMeta.branchId;
        buf.worktreeId = rootMeta.worktreeId;
        buf.workspaceId = workspace.workspace_id;
      }
    }
  });
}
