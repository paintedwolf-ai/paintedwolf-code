export type FileRowAddress = {
  rootId: string;
  path: string;
  name: string;
  isDir: boolean;
  isRoot: boolean;
  deleted: boolean;
  workspaceKey?: string;
};

export type BreadcrumbAddress = {
  rootId: string;
  path: string;
  isDir: boolean;
};

/** Reads the exact address of a files-tree row without trimming its path or name. */
export function readFileRowAddress(row: HTMLElement): FileRowAddress | null {
  const rootId = row.dataset.root?.trim() ?? "";
  if (!rootId) return null;
  const isRoot = row.dataset.isroot === "true";
  const rawPath = row.dataset.path ?? "";
  const path = rawPath === "" ? (isRoot ? "." : "") : rawPath;
  if (!path) return null;
  const name = row.dataset.name || path;
  const isDir = row.dataset.isdir === "true";
  const deleted = row.dataset.deleted === "true";
  const workspaceKey = row.dataset.workspaceKey?.trim() || undefined;
  return {
    rootId,
    path,
    name,
    isDir,
    isRoot,
    deleted,
    ...(workspaceKey ? { workspaceKey } : {}),
  };
}

/** Reads the exact address of a file-path breadcrumb without trimming its path. */
export function readBreadcrumbAddress(crumb: HTMLElement): BreadcrumbAddress | null {
  const rootId = crumb.dataset.root?.trim() ?? "";
  const path = crumb.dataset.path ?? "";
  const isDir = crumb.dataset.isdir === "true";
  if (!rootId || !path) return null;
  return { rootId, path, isDir };
}
