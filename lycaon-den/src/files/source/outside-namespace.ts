import { createSignal } from "solid-js";

/** Source history pairs this ID with the host path minus its leading slash. */
const outsideRoots = new Map<string, string>();
const [outsideRootVersion, bumpOutsideRootVersion] = createSignal(0);

export const OUTSIDE_ROOT_LABEL = "Outside project";

export function recordOutsideRoot(projectId: string, rootId: string): void {
  if (!rootId || outsideRoots.get(projectId) === rootId) return;
  outsideRoots.set(projectId, rootId);
  bumpOutsideRootVersion(value => value + 1);
}

export function clearOutsideRoot(projectId: string): void {
  if (!outsideRoots.delete(projectId)) return;
  bumpOutsideRootVersion(value => value + 1);
}

export function outsideRootId(projectId: string): string | undefined {
  outsideRootVersion();
  return outsideRoots.get(projectId);
}

export function isOutsideRoot(projectId: string, rootId: string | undefined): boolean {
  return !!rootId && outsideRootId(projectId) === rootId;
}

export function isKnownOutsideRoot(rootId: string): boolean {
  outsideRootVersion();
  for (const id of outsideRoots.values()) if (id === rootId) return true;
  return false;
}

export function outsideFileId(projectId: string, file: { rootId: string; fileId?: string | null }): string | undefined {
  return isOutsideRoot(projectId, file.rootId) ? file.fileId ?? undefined : undefined;
}

export function outsideHostPath(path: string): string {
  return `/${path.replace(/^\/+/, "")}`;
}

export function outsideHostDirectory(path: string): string {
  const host = outsideHostPath(path);
  const slash = host.lastIndexOf("/");
  return slash <= 0 ? "/" : host.slice(0, slash);
}
