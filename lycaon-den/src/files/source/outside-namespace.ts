import { createSignal, type Signal } from "solid-js";

/** Source history pairs this ID with the host path minus its leading slash. */
const outsideRoots = new Map<string, string>();
const outsideRootVersions = new Map<string, Signal<number>>();
const [outsideRootVersion, bumpOutsideRootVersion] = createSignal(0);

export const OUTSIDE_ROOT_LABEL = "Outside project";

function outsideRootVersionSignal(projectId: string): Signal<number> {
  let entry = outsideRootVersions.get(projectId);
  if (!entry) {
    entry = createSignal(0);
    outsideRootVersions.set(projectId, entry);
  }
  return entry;
}

export function recordOutsideRoot(projectId: string, rootId: string): void {
  if (!rootId || outsideRoots.get(projectId) === rootId) return;
  outsideRoots.set(projectId, rootId);
  outsideRootVersionSignal(projectId)[1](value => value + 1);
  bumpOutsideRootVersion(value => value + 1);
}

export function clearOutsideRoot(projectId: string): void {
  if (!outsideRoots.delete(projectId)) return;
  outsideRootVersionSignal(projectId)[1](value => value + 1);
  bumpOutsideRootVersion(value => value + 1);
}

export function outsideRootId(projectId: string): string | undefined {
  outsideRootVersionSignal(projectId)[0]();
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

/** Only an outside tab opens by file ID. Project files use their checkout-relative path. */
export function editorDocumentAddress(projectId: string, file: { rootId: string; path: string; fileId?: string | null }) {
  const fileId = outsideFileId(projectId, file);
  return fileId ? { file_id: fileId } : { path: file.path, root_id: file.rootId };
}

export function outsideHostPath(path: string): string {
  return `/${path.replace(/^\/+/, "")}`;
}

export function outsideHostDirectory(path: string): string {
  const host = outsideHostPath(path);
  const slash = host.lastIndexOf("/");
  return slash <= 0 ? "/" : host.slice(0, slash);
}
