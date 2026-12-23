import type { Project, ProjectRoot, WatchGate } from "../api/types.ts";
import { WATCH_GATE_KIND } from "../api/vocab.generated.ts";

export type Folder = Pick<ProjectRoot, "id" | "label" | "path">;
export type FieldProblem = { field: string; reason: string };

export function watchFolders(project: Project): Folder[] {
  return project.roots.filter(folder => folder.id && folder.id !== project.outside_root_id);
}

const binding = (raw: string) => raw.trim().replace(/^@/, "").trim();

export function boundFolder(folders: readonly Folder[], raw?: string): Folder | undefined {
  const token = binding(raw ?? "");
  if (!token) return;
  const matches = folders.filter(folder => folder.id === token || binding(folder.label) === token);
  return matches.length === 1 ? matches[0] : undefined;
}

function relativePath(path: string) {
  if (!path || path.startsWith("/") || path.includes("\\") || /^[a-z]:/i.test(path)) return false;
  let depth = 0;
  for (const part of path.split("/")) {
    if (part === "..") depth--;
    else if (part && part !== ".") depth++;
    if (depth < 0) return false;
  }
  return true;
}

export function prepareSelector(selector: WatchGate, folders: readonly Folder[], prefix: string): WatchGate | FieldProblem {
  const root_id = selector.root_id?.trim();
  if (!boundFolder(folders, root_id)) {
    return { field: prefix + "-root", reason: "Choose an attached project folder with an unambiguous binding." };
  }
  if (selector.kind === WATCH_GATE_KIND.GIT_REF) {
    const ref = selector.ref?.trim() ?? "";
    if (!ref.startsWith("refs/") || ref.length === 5 || ref.includes("..")) {
      return { field: prefix + "-ref", reason: "Enter a full Git ref beginning with refs/ and without two consecutive dots." };
    }
    return { kind: "git_ref", root_id, ref };
  }
  const path = selector.path?.trim() ?? "";
  if (!relativePath(path)) {
    return { field: prefix + "-path", reason: "Enter a relative path inside the selected folder." };
  }
  const glob = selector.glob?.trim();
  if (glob && new TextEncoder().encode(glob).length > 256) {
    return { field: prefix + "-glob", reason: "Use at most 256 UTF-8 bytes for the glob." };
  }
  return { kind: "file_change", root_id, path, ...(glob ? { glob } : {}) };
}
