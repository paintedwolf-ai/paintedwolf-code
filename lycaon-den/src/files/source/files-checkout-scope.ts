import { findInventoryWorktree, worktreeChoiceScope } from "../../components/git/worktree-inventory.ts";
import { WORKTREE_KIND_LABELS } from "../../components/git/git-worktree-inspection.ts";
import { projectFilesStateIfPresent, type FileBuffer, type WorkspaceRootCheckout } from "../documents/files-buffer-state.ts";

/** Reactive picked worktree ids of a project for the window's current chat, published by the window scope. */
export function activeProjectWorktreeIds(projectId: string): readonly string[] | undefined {
  return worktreeChoiceScope()?.pickedWorktreeIds(projectId);
}

/** Reactive checkout a root resolved to in the project's latest published workspace. */
export function workspaceRootCheckout(projectId: string, rootId: string): WorkspaceRootCheckout | undefined {
  return projectFilesStateIfPresent(projectId.trim())?.rootCheckouts[rootId.trim()];
}

/** A displayed root can lag behind the workspace during a checkout switch. */
export function rootOpenScope(
  projectId: string,
  roots: readonly { path: string }[],
  root: { id: string; path: string },
) {
  const checkout = workspaceRootCheckout(projectId, root.id);
  return {
    projectId,
    projectRoots: roots.map((r) => r.path),
    worktreeId: checkout?.path === root.path ? checkout.worktreeId : undefined,
  };
}

/** Use the root's worktree ID when it shows the project folder. Otherwise use the repository's. */
function projectFolderWorktreeId(projectId: string, rootId: string): string | undefined {
  const root = workspaceRootCheckout(projectId, rootId);
  if (!root?.worktreeId) return undefined;
  if (root.branchId === "") return root.worktreeId;
  return findInventoryWorktree(projectId, root.worktreeId)?.view.project_checkout_id?.trim() || undefined;
}

/** Resolves the durable host branch_id for a checkout UUID, preserving "" for the trunk checkout. */
export function branchIdForWorktree(
  projectId: string,
  rootId: string,
  worktreeId: string | undefined,
): string | undefined {
  const wid = worktreeId?.trim() ?? "";
  if (!wid) return undefined;
  if (projectFolderWorktreeId(projectId, rootId) === wid) return "";
  if (findInventoryWorktree(projectId, wid)?.entry.is_project_checkout) return "";
  return `worktree:${wid}`;
}

/** Resolves a checkout's mapped physical root path when known. */
export function resolveCheckoutRootPath(
  projectId: string,
  rootId: string,
  worktreeId: string | undefined,
  fallbackRootPath?: string,
): string | undefined {
  const wid = worktreeId?.trim() ?? "";
  if (!wid) return fallbackRootPath;
  const root = workspaceRootCheckout(projectId, rootId);
  if (root?.worktreeId === wid && root.path) return root.path;
  const found = findInventoryWorktree(projectId, wid);
  const path = found?.entry.path;
  if (!found || !path) return fallbackRootPath;
  if (!fallbackRootPath) return path;
  const projectEntry = found.view.worktrees.find((w) => w.is_project_checkout && w.path);
  if (projectEntry) {
    const normRoot = fallbackRootPath.replace(/\\/g, "/").replace(/\/+$/, "");
    const normTop = projectEntry.path.replace(/\\/g, "/").replace(/\/+$/, "");
    if (normRoot === normTop) return path;
    if (normRoot.startsWith(`${normTop}/`)) {
      return `${path.replace(/\/+$/, "")}/${normRoot.slice(normTop.length + 1)}`;
    }
  }
  return path;
}

/** Extracts a checkout UUID from a durable branch_id ("worktree:<uuid>") when present. */
export function worktreeIdFromBranchId(branchId: string | undefined | null): string | undefined {
  const trimmed = branchId?.trim() ?? "";
  return trimmed.startsWith("worktree:") ? trimmed.slice("worktree:".length) || undefined : undefined;
}

/**
 * Returns the linked worktree ID for a checkout-scoped buffer, root, or entry,
 * or `undefined` when it belongs to the project folder (`branchId` empty or absent).
 */
export function linkedCheckoutWorktreeId(
  target: { branchId?: string | null } | undefined | null,
): string | undefined {
  return worktreeIdFromBranchId(target?.branchId);
}

/** Resolves the explicit checkout UUID addressing a specific buffer, independent of the visible tree. */
export function bufferCheckoutWorktreeId(
  projectId: string,
  buffer: Pick<FileBuffer, "rootId"> & Partial<Pick<FileBuffer, "worktreeId" | "branchId">>,
  fallbackWorktreeIds?: readonly string[],
): string | readonly string[] | undefined {
  const explicit = buffer.worktreeId?.trim() || worktreeIdFromBranchId(buffer.branchId);
  if (explicit) return explicit;
  if (buffer.branchId === "") {
    const trunkId = projectFolderWorktreeId(projectId, buffer.rootId);
    if (trunkId) return trunkId;
  }
  return fallbackWorktreeIds && fallbackWorktreeIds.length > 0 ? fallbackWorktreeIds : undefined;
}

/** Short disambiguating label for a buffer's checkout when same-named files are open across checkouts. */
export function bufferCheckoutQualifier(buffer: Partial<Pick<FileBuffer, "branchId" | "worktreeId" | "checkoutLabel" | "checkoutUnavailable">>): string {
  const base = buffer.checkoutLabel?.trim()
    || (buffer.branchId?.startsWith("worktree:")
      ? `Worktree ${buffer.branchId.slice("worktree:".length, "worktree:".length + 8)}`
      : buffer.branchId === ""
        ? WORKTREE_KIND_LABELS.projectFolder
        : "");
  if (buffer.checkoutUnavailable) {
    return base ? `${base} (not on disk)` : "Worktree not on disk";
  }
  return base;
}
