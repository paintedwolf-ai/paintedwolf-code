import type { CheckoutWriteTarget } from "../../api/http.ts";
import { findInventoryWorktree, worktreeChoiceScope } from "../../components/git/worktree-inventory.ts";
import { slashPath } from "../../platform/files/reveal-in-file-manager.ts";
export type { CheckoutWriteTarget };
import { recoverPickRefusal, WORKTREE_KIND_LABELS } from "../../components/git/git-worktree-inspection.ts";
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
    const normRoot = slashPath(fallbackRootPath).replace(/\/+$/, "");
    const normTop = slashPath(projectEntry.path).replace(/\/+$/, "");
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

type BufferAddress = Pick<FileBuffer, "rootId" | "branchId" | "worktreeId" | "checkoutUnavailable">;

/** A tab can point to another checkout of a root while the tree stays put. */
export function isDisplayedRootCheckout(projectId: string, buffer: BufferAddress): boolean {
  const root = workspaceRootCheckout(projectId, buffer.rootId);
  if (!root) return !linkedCheckoutWorktreeId(buffer);
  if (buffer.branchId !== undefined && buffer.branchId !== root.branchId) return false;
  return !buffer.worktreeId || !root.worktreeId || buffer.worktreeId === root.worktreeId;
}

/** A path read carries the whole displayed workspace, but only the tab's checkout is required on retry. */
function bufferReadScope(projectId: string, buffer: BufferAddress) {
  if (buffer.checkoutUnavailable) throw new Error("The file’s checkout is no longer available.");
  const displayed = isDisplayedRootCheckout(projectId, buffer);
  const checkoutId = singleCheckoutWorktreeId(resolveBufferWriteTarget(projectId, buffer)?.worktreeId) ?? undefined;
  const roots = projectFilesStateIfPresent(projectId)?.rootCheckouts;
  if (buffer.branchId === "" && !checkoutId && (!displayed || !roots?.[buffer.rootId])) {
    throw new Error("The project folder checkout is not available yet. Refresh and try again.");
  }
  if (!displayed) return { checkoutId, worktreeIds: checkoutId };
  if (!roots?.[buffer.rootId]) return { checkoutId, worktreeIds: checkoutId ?? activeProjectWorktreeIds(projectId) };
  const ids = new Set<string>();
  if (checkoutId) ids.add(checkoutId);
  for (const root of Object.values(roots)) {
    const id = root.worktreeId || linkedCheckoutWorktreeId(root);
    if (id) ids.add(id);
  }
  const selected = [...ids];
  return { checkoutId, worktreeIds: selected.length > 1 ? selected : selected[0] };
}

/** A refused pick for another repository can be dropped, but the file's own checkout must survive. */
export function readByPath<T>(projectId: string, buffer: BufferAddress, read: (ids?: string | readonly string[]) => Promise<T>) {
  const { checkoutId, worktreeIds } = bufferReadScope(projectId, buffer);
  return recoverPickRefusal("read", { projectId, worktreeIds }, (ids) => {
    if (checkoutId && !(typeof ids === "string" ? ids === checkoutId : ids?.includes(checkoutId))) {
      throw new Error("The file’s checkout is no longer available.");
    }
    return read(ids);
  });
}

/** Outside files are addressed by their project file ID. Path opens need a known checkout. */
export function openByCheckout<T>(
  projectId: string,
  buffer: BufferAddress,
  outsideId: string | undefined,
  open: (target: CheckoutWriteTarget) => Promise<T>,
) {
  if (outsideId) return open({ checkoutTarget: "project" });
  const target = resolveBufferWriteTarget(projectId, buffer);
  if (!target) throw new Error(UNKNOWN_CHECKOUT_WRITE_ERROR);
  return readByPath(projectId, buffer, ids => open(ids ? { worktreeId: ids } : target));
}

/**
 * Normalizes a checkout selector to a single UUID string, `undefined` when absent,
 * or `null` when multiple distinct checkouts make the target ambiguous.
 */
export function singleCheckoutWorktreeId(
  worktreeId: string | readonly string[] | undefined,
): string | null | undefined {
  if (worktreeId === undefined) return undefined;
  if (typeof worktreeId === "string") {
    const trimmed = worktreeId.trim();
    return trimmed || undefined;
  }
  const unique = [...new Set(worktreeId.map((id) => id.trim()).filter(Boolean))];
  if (unique.length === 0) return undefined;
  if (unique.length === 1) return unique[0];
  return null;
}

/** Resolves the explicit checkout UUID addressing a specific buffer, independent of the visible tree. */
export function bufferCheckoutWorktreeId(
  projectId: string | undefined,
  buffer: Pick<FileBuffer, "rootId"> & Partial<Pick<FileBuffer, "worktreeId" | "branchId">>,
  fallbackWorktreeIds?: readonly string[],
): string | readonly string[] | undefined {
  const explicit = buffer.worktreeId?.trim() || worktreeIdFromBranchId(buffer.branchId);
  if (explicit) return explicit;
  if (buffer.branchId === "" && projectId) {
    const trunkId = projectFolderWorktreeId(projectId, buffer.rootId);
    if (trunkId) return trunkId;
  }
  return fallbackWorktreeIds && fallbackWorktreeIds.length > 0 ? fallbackWorktreeIds : undefined;
}

/** Resolves the explicit checkout write target for a displayed tree root, or null when unknown. */
function resolveRootWriteTarget(
  projectId: string,
  rootId: string,
  displayedRootPath?: string,
): CheckoutWriteTarget | null {
  const root = workspaceRootCheckout(projectId, rootId);
  if (!root) return null;
  if (displayedRootPath && root.path && root.path !== displayedRootPath) return null;
  const wid = root.worktreeId?.trim() || worktreeIdFromBranchId(root.branchId);
  if (wid) return { worktreeId: wid };
  if (root.branchId === "") return { checkoutTarget: "project" };
  return null;
}

/** A command captures the tab's own checkout. Only an unaddressed tab inherits the chat's checkout. */
export function bufferCommandCheckout(
  buffer: BufferAddress,
  projectId?: string,
): CheckoutWriteTarget | null | undefined {
  if (buffer.checkoutUnavailable) return null;
  const id = bufferCheckoutWorktreeId(projectId, buffer);
  if (id) return { worktreeId: id };
  return buffer.branchId === "" ? { checkoutTarget: "project" } : undefined;
}

/** Resolves the explicit checkout write target for a buffer, or null when unknown or unavailable. */
export function resolveBufferWriteTarget(
  projectId: string,
  buffer: Pick<FileBuffer, "rootId"> & Partial<Pick<FileBuffer, "worktreeId" | "branchId" | "checkoutUnavailable">>,
): CheckoutWriteTarget | null {
  const captured = bufferCommandCheckout(buffer, projectId);
  return captured === undefined ? resolveRootWriteTarget(projectId, buffer.rootId) : captured;
}

export const UNKNOWN_CHECKOUT_WRITE_ERROR =
  "The folder's checkout is not known yet. Refresh and try again.";

/** Converts an explicit worktree selector into a CheckoutWriteTarget, or resolves the root's checkout. */
export function checkoutWriteTargetFor(
  projectId: string,
  rootId: string,
  explicitWorktreeId?: string | readonly string[],
): CheckoutWriteTarget | null {
  const single = singleCheckoutWorktreeId(explicitWorktreeId);
  if (single) return { worktreeId: single };
  if (Array.isArray(explicitWorktreeId) && explicitWorktreeId.length > 0) {
    return { worktreeId: explicitWorktreeId };
  }
  return resolveRootWriteTarget(projectId, rootId);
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
