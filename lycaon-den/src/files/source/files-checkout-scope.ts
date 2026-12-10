import type { SourceWorkspaceRoot } from "../../api/types.ts";
import { findInventoryWorktree, worktreeChoiceScope } from "../../components/git/worktree-inventory.ts";
import type { FileBuffer } from "../documents/files-buffer-state.ts";

type WorkspaceRootCheckoutMeta = {
  rootId: string;
  path: string;
  branchId: string;
  repoId?: string;
  worktreeId?: string;
};

const rootCheckoutsByProject = new Map<string, Record<string, WorkspaceRootCheckoutMeta>>();
const trunkWorktreeByProjectRoot = new Map<string, string>();
const checkoutRootPaths = new Map<string, string>();

function projectRootKey(projectId: string, rootId: string): string {
  return `${projectId.trim()}\0${rootId.trim()}`;
}

function checkoutRootKey(projectId: string, rootId: string, worktreeId: string): string {
  return `${projectId.trim()}\0${rootId.trim()}\0${worktreeId.trim()}`;
}

/** Reactive picked worktree ids of a project for the window's current chat, published by the window scope. */
export function activeProjectWorktreeIds(projectId: string): readonly string[] | undefined {
  return worktreeChoiceScope()?.pickedWorktreeIds(projectId);
}

/** Records the checkout identity that resolved each root in the current workspace. */
export function recordWorkspaceRootCheckouts(
  projectId: string,
  roots: readonly SourceWorkspaceRoot[],
): Record<string, WorkspaceRootCheckoutMeta> {
  const pid = projectId.trim();
  const map: Record<string, WorkspaceRootCheckoutMeta> = {};
  for (const root of roots) {
    const rootId = root.id.trim();
    const branchId = root.branch_id?.trim() ?? "";
    const repoId = root.repo_id?.trim() || undefined;
    const worktreeId = root.worktree_id?.trim() || undefined;
    map[rootId] = { rootId, path: root.path, branchId, repoId, worktreeId };
    if (worktreeId && root.path) {
      checkoutRootPaths.set(checkoutRootKey(pid, rootId, worktreeId), root.path);
    }
    if (branchId === "" && worktreeId) {
      trunkWorktreeByProjectRoot.set(projectRootKey(pid, rootId), worktreeId);
    }
  }
  rootCheckoutsByProject.set(pid, map);
  return map;
}

/** Resolves the durable host branch_id for a checkout UUID, preserving "" for the trunk checkout. */
export function branchIdForWorktree(
  projectId: string,
  rootId: string,
  worktreeId: string | undefined,
): string | undefined {
  const wid = worktreeId?.trim() ?? "";
  if (!wid) return undefined;
  if (trunkWorktreeByProjectRoot.get(projectRootKey(projectId, rootId)) === wid) return "";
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
  const direct = checkoutRootPaths.get(checkoutRootKey(projectId, rootId, wid));
  if (direct) return direct;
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

export function workspaceRootCheckout(projectId: string, rootId: string): WorkspaceRootCheckoutMeta | undefined {
  return rootCheckoutsByProject.get(projectId.trim())?.[rootId.trim()];
}

export function resetWorkspaceRootCheckoutsForTests(): void {
  rootCheckoutsByProject.clear();
  trunkWorktreeByProjectRoot.clear();
  checkoutRootPaths.clear();
}

/** Extracts a checkout UUID from a durable branch_id ("worktree:<uuid>") when present. */
export function worktreeIdFromBranchId(branchId: string | undefined | null): string | undefined {
  const trimmed = branchId?.trim() ?? "";
  return trimmed.startsWith("worktree:") ? trimmed.slice("worktree:".length) || undefined : undefined;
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
    const trunkId = trunkWorktreeByProjectRoot.get(projectRootKey(projectId, buffer.rootId));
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
        ? "Project folder"
        : "");
  if (buffer.checkoutUnavailable) {
    return base ? `${base} (not on disk)` : "Worktree not on disk";
  }
  return base;
}
