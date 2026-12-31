import type { EditorDocument } from "../api/types.ts";
import { adoptFilesWorkspaceRoots } from "../files/source/adopt-files-workspace-roots.ts";

/** Publish the project folders before exercising commands that require a known checkout. */
export function publishProjectFolders(projectId: string, ...rootIds: string[]): void {
  publishFolders(projectId, "workspace-1", rootIds);
}

export function adoptDocumentProjectFolder(document: EditorDocument): void {
  publishFolders(document.project_id, document.workspace_id, [document.root_id]);
}

function publishFolders(projectId: string, workspaceId: string, rootIds: string[]): void {
  adoptFilesWorkspaceRoots(projectId, {
    workspace_id: workspaceId,
    session_scoped: false,
    roots: rootIds.map((id) => ({
      id,
      path: rootIds.length === 1 ? "/repo" : `/repo/${id}`,
      branch_id: "",
      watch: { state: "live", recursive: true, unwatched_directories: 0 },
    })),
    outside_root_id: "outside",
    inventory: { status: "ready", complete: true, roots_generation: 1, indexed_files: 1 },
  });
}

export function publishLinkedFolder(projectId: string, rootId: string, worktreeId: string): void {
  adoptFilesWorkspaceRoots(projectId, {
    workspace_id: "workspace-linked",
    session_scoped: true,
    roots: [{
      id: rootId, path: "/repo-linked",
      branch_id: `worktree:${worktreeId}`, worktree_id: worktreeId,
      watch: { state: "live", recursive: true, unwatched_directories: 0 },
    }],
    outside_root_id: "outside",
    inventory: { status: "ready", complete: true, roots_generation: 2, indexed_files: 1 },
  });
}
