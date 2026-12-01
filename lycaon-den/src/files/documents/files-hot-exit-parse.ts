import type { DenFilesHotExitBuffer, DenFilesHotExitProject, DenFilesHotExitState } from "../../../shared/app-state-types.ts";

export function parseFilesHotExitState(raw: unknown): DenFilesHotExitState | undefined {
  if (typeof raw !== "object" || raw === null || Array.isArray(raw)) return undefined;
  const source = (raw as { byProject?: unknown }).byProject;
  if (typeof source !== "object" || source === null || Array.isArray(source)) return undefined;
  const byProject: Record<string, DenFilesHotExitProject> = {};
  for (const [projectId, value] of Object.entries(source)) { const parsed = parseProject(value); if (parsed) byProject[projectId] = parsed; }
  return Object.keys(byProject).length ? { byProject } : undefined;
}

function parseProject(value: unknown): DenFilesHotExitProject | null {
  if (typeof value !== "object" || value === null || Array.isArray(value)) return null;
  const row = value as Partial<DenFilesHotExitProject>;
  if (!Array.isArray(row.buffers)) return null;
  const buffers: DenFilesHotExitBuffer[] = [];
  let activeIndex: number | undefined;
  for (const [index, value] of row.buffers.entries()) {
    if (typeof value !== "object" || value === null || Array.isArray(value)) continue;
    const buf = value as Partial<DenFilesHotExitBuffer>;
    if (typeof buf.rootId !== "string" || typeof buf.path !== "string" ||
      (buf.kind !== "text" && buf.kind !== "image" && buf.kind !== "info")) continue;
    if (index === row.activeIndex) activeIndex = buffers.length;
    buffers.push({ ...(typeof buf.documentId === "string" ? { documentId: buf.documentId } : {}),
      ...(typeof buf.clientId === "string" ? { clientId: buf.clientId } : {}), rootId: buf.rootId, path: buf.path, kind: buf.kind,
      ...(typeof buf.rootLabel === "string" ? { rootLabel: buf.rootLabel } : {}),
      ...(typeof buf.branchId === "string" && buf.branchId ? { branchId: buf.branchId } : {}),
      ...(typeof buf.checkoutId === "string" && buf.checkoutId ? { checkoutId: buf.checkoutId } : {}),
      ...(typeof buf.checkoutLabel === "string" && buf.checkoutLabel ? { checkoutLabel: buf.checkoutLabel } : {}),
      ...(buf.decodeAs === "utf-16le" || buf.decodeAs === "utf-16be" ? { decodeAs: buf.decodeAs } : {}),
      ...(buf.pinned === true ? { pinned: true } : {}), ...(buf.preview === true ? { preview: true } : {}) });
  }
  if (!buffers.length) return null;
  return { buffers, ...(activeIndex !== undefined ? { activeIndex } : {}) };
}
