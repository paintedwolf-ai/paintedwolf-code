import { TAURI_PLATFORM } from "../../shared/shell-vocabulary.generated.ts";
import type { Project } from "./types.ts";
import {
  isAbsolutePath,
  normalizePathForJail,
  pathIsUnderProjectRoots,
  slashPath,
} from "../platform/files/reveal-in-file-manager.ts";
import { tauriPlatform, type TauriPlatform } from "../platform/runtime.ts";

export function basenameOfPath(path: string, platform: TauriPlatform | null = tauriPlatform()): string {
  const parts = slashPath(path, platform).split("/").filter(Boolean);
  return parts[parts.length - 1] || path || "file";
}

export type ResolveProjectRoot = {
  id: string;
  path: string;
  is_primary?: boolean;
  /** Root token in `@label/relative-path` addresses. */
  label?: string;
};

/** Splits the host-qualified `@label/rel` path grammar. */
export function splitQualifiedRootPath(
  rel: string,
): { label: string; rest: string } | null {
  if (!rel.startsWith("@")) return null;
  const slash = rel.indexOf("/");
  const label = (slash < 0 ? rel : rel.slice(0, slash)).slice(1).trim();
  if (!label) return null;
  return { label, rest: slash < 0 ? "" : rel.slice(slash + 1) };
}

export type ResolveProjectFileInput = {
  roots: readonly ResolveProjectRoot[];
  /** Session's active root (`workspace_root_id`); bare paths resolve here, or nowhere once it is gone. */
  activeRootId?: string;
};

export type ResolveProjectFileOk = {
  absolutePath: string;
  rootId: string;
};

export type ResolveProjectFileErr = {
  error: string;
};

export type ResolveProjectFileResult =
  | ResolveProjectFileOk
  | ResolveProjectFileErr;

export function projectMatchesDir(
  project: Project,
  projectDir: string,
  platform: TauriPlatform | null = tauriPlatform(),
): boolean {
  if (!projectDir.trim()) return false;
  const normalized = normalizePathForJail(projectDir, platform);
  if (!normalized) return false;
  const windows = platform === TAURI_PLATFORM.WINDOWS;
  const same = (a: string, b: string) =>
    windows ? a.toLowerCase() === b.toLowerCase() : a === b;
  return project.roots.some((r) => {
    if (!r.path?.trim()) return false;
    const rootNormalized = normalizePathForJail(r.path, platform);
    return Boolean(rootNormalized) && same(rootNormalized, normalized);
  });
}

export function normalizeRepoRelativePath(relPath: string): string {
  return slashPath(relPath.trim()).replace(/^\/+/, "");
}

function joinRootRelative(
  rootAbs: string,
  relNormalized: string,
  platform: TauriPlatform | null,
): string {
  const rootN = normalizePathForJail(rootAbs, platform);
  const windows = platform === TAURI_PLATFORM.WINDOWS;
  const sep = windows ? "\\" : "/";
  const relOs = windows
    ? relNormalized.replace(/\//g, "\\")
    : relNormalized;
  const base = rootN.endsWith(sep) ? rootN.slice(0, -1) : rootN;
  if (!relOs) return normalizePathForJail(base || rootN, platform);
  return normalizePathForJail(`${base}${sep}${relOs}`, platform);
}

function rootPrefixLength(
  absolutePath: string,
  rootAbs: string,
  platform: TauriPlatform | null,
): number {
  if (!pathIsUnderProjectRoots(absolutePath, [rootAbs], platform)) return -1;
  return normalizePathForJail(rootAbs, platform).length;
}

/** Nested roots resolve to their most specific container. */
export function longestMatchingRoot(
  absolutePath: string,
  roots: readonly ResolveProjectRoot[],
  platform: TauriPlatform | null = tauriPlatform(),
): ResolveProjectRoot | undefined {
  let best: ResolveProjectRoot | undefined;
  let bestLen = -1;
  for (const root of roots) {
    if (!root.path?.trim() || !root.id?.trim()) continue;
    const len = rootPrefixLength(absolutePath, root.path, platform);
    if (len > bestLen) {
      bestLen = len;
      best = root;
    }
  }
  return best;
}

/** Bare paths resolve against the named active root, or the primary root when none is named. */
function baseRootForBarePath(
  roots: readonly ResolveProjectRoot[],
  activeRootId?: string,
): ResolveProjectRoot | undefined {
  const want = activeRootId?.trim();
  if (want) return roots.find((root) => root.id === want);
  return roots.find((root) => root.is_primary === true) ?? roots[0];
}

/** Resolves paths contained by an attached root. */
export function resolveProjectFile(
  project: ResolveProjectFileInput,
  relPath: string,
  platform: TauriPlatform | null = tauriPlatform(),
): ResolveProjectFileResult {
  const roots = project.roots.filter(
    (r) => typeof r.id === "string" && r.id.trim() && typeof r.path === "string" && r.path.trim(),
  );
  if (roots.length === 0) {
    return { error: "no_roots" };
  }

  if (relPath.trim() === "") {
    return { error: "empty_path" };
  }

  let candidate: string;
  if (isAbsolutePath(relPath, platform)) {
    candidate = normalizePathForJail(relPath, platform);
  } else {
    const rel = slashPath(relPath, platform).replace(/^\/+/, "");
    if (rel.trim() === "") {
      return { error: "empty_path" };
    }
    const qualified = splitQualifiedRootPath(rel);
    if (qualified) {
      // An unknown root label cannot resolve beneath the primary root.
      const labeled = roots.find(
        (root) => root.label?.trim().toLowerCase() === qualified.label.toLowerCase(),
      );
      if (!labeled) {
        return { error: "outside_roots" };
      }
      candidate = qualified.rest
        ? joinRootRelative(labeled.path, qualified.rest, platform)
        : normalizePathForJail(labeled.path, platform);
    } else {
      const base = baseRootForBarePath(roots, project.activeRootId);
      if (!base) {
        return { error: "outside_roots" };
      }
      candidate = joinRootRelative(base.path, rel, platform);
    }
  }

  if (!candidate || !isAbsolutePath(candidate, platform)) {
    return { error: "invalid_path" };
  }

  const containingRoot = longestMatchingRoot(candidate, roots, platform);
  if (!containingRoot) {
    return { error: "outside_roots" };
  }

  return {
    absolutePath: candidate,
    rootId: containingRoot.id,
  };
}

/** Relative paths use forward slashes; the root itself is ".". */
export function relativeUnderRoot(
  absolutePath: string,
  rootAbs: string,
  platform: TauriPlatform | null = tauriPlatform(),
): string | null {
  if (!pathIsUnderProjectRoots(absolutePath, [rootAbs], platform)) {
    return null;
  }
  const abs = normalizePathForJail(absolutePath, platform);
  const root = normalizePathForJail(rootAbs, platform);
  const windows = platform === TAURI_PLATFORM.WINDOWS;
  const equal = windows
    ? abs.toLowerCase() === root.toLowerCase()
    : abs === root;
  if (equal) return ".";
  const sep = windows ? "\\" : "/";
  const prefix = root.endsWith(sep) ? root : `${root}${sep}`;
  return slashPath(abs.slice(prefix.length), platform);
}
