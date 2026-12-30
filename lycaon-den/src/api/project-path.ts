import { TAURI_PLATFORM } from "../../shared/shell-vocabulary.generated.ts";
import type { Project } from "./types.ts";
import {
  isAbsolutePath,
  normalizePathForJail,
  pathIsUnderProjectRoots,
} from "../platform/files/reveal-in-file-manager.ts";
import { tauriPlatform, type TauriPlatform } from "../platform/runtime.ts";

/** Both path separators are accepted in labels. */
export function basenameOfPath(path: string): string {
  const parts = path.replace(/\\/g, "/").split("/").filter(Boolean);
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
  /** Session's active root (`workspace_root_id`); bare paths resolve here first. */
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
): boolean {
  const normalized = projectDir.replace(/\/$/, "");
  return project.roots.some(
    (r) => r.path.replace(/\/$/, "") === normalized,
  );
}

export function normalizeRepoRelativePath(relPath: string): string {
  return relPath.trim().replace(/\\/g, "/").replace(/^\/+/, "");
}

function joinRootRelative(
  rootAbs: string,
  relNormalized: string,
  platform: TauriPlatform | null,
  preserveWhitespace = false,
): string {
  const rootN = normalizePathForJail(rootAbs, platform);
  const windows = platform === TAURI_PLATFORM.WINDOWS;
  const sep = windows ? "\\" : "/";
  const relOs = windows
    ? relNormalized.replace(/\//g, "\\")
    : relNormalized;
  const base = rootN.endsWith(sep) ? rootN.slice(0, -1) : rootN;
  if (!relOs) return normalizePathForJail(base || rootN, platform);
  return normalizePathForJail(`${base}${sep}${relOs}`, platform, preserveWhitespace);
}

function rootPrefixLength(
  absolutePath: string,
  rootAbs: string,
  platform: TauriPlatform | null,
  preserveWhitespace = false,
): number {
  if (!pathIsUnderProjectRoots(absolutePath, [rootAbs], platform, preserveWhitespace)) return -1;
  return normalizePathForJail(rootAbs, platform).length;
}

/** Nested roots resolve to their most specific container. */
export function longestMatchingRoot(
  absolutePath: string,
  roots: readonly ResolveProjectRoot[],
  platform: TauriPlatform | null = tauriPlatform(),
  preserveWhitespace = false,
): ResolveProjectRoot | undefined {
  let best: ResolveProjectRoot | undefined;
  let bestLen = -1;
  for (const root of roots) {
    if (!root.path?.trim() || !root.id?.trim()) continue;
    const len = rootPrefixLength(absolutePath, root.path, platform, preserveWhitespace);
    if (len > bestLen) {
      bestLen = len;
      best = root;
    }
  }
  return best;
}

/** Bare paths resolve against the session's active root, then the primary root. */
function baseRootForBarePath(
  roots: readonly ResolveProjectRoot[],
  activeRootId?: string,
): ResolveProjectRoot {
  const want = activeRootId?.trim();
  if (want) {
    const active = roots.find((root) => root.id === want);
    if (active) return active;
  }
  return roots.find((root) => root.is_primary === true) ?? roots[0]!;
}

/** Resolves paths contained by an attached root. */
export function resolveProjectFile(
  project: ResolveProjectFileInput,
  relPath: string,
  platform: TauriPlatform | null = tauriPlatform(),
  opts?: { preserveWhitespace?: boolean },
): ResolveProjectFileResult {
  const roots = project.roots.filter(
    (r) => typeof r.id === "string" && r.id.trim() && typeof r.path === "string" && r.path.trim(),
  );
  if (roots.length === 0) {
    return { error: "no_roots" };
  }

  const preserveWhitespace = opts?.preserveWhitespace === true;
  const raw = preserveWhitespace ? relPath : relPath.trim();
  if (!raw) {
    return { error: "empty_path" };
  }

  let candidate: string;
  if (isAbsolutePath(raw, platform)) {
    candidate = normalizePathForJail(raw, platform, preserveWhitespace);
  } else {
    const rel = preserveWhitespace
      ? raw.replace(/\\/g, "/").replace(/^\/+/, "")
      : normalizeRepoRelativePath(raw);
    if (!rel) {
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
        ? joinRootRelative(labeled.path, qualified.rest, platform, preserveWhitespace)
        : normalizePathForJail(labeled.path, platform);
    } else {
      const base = baseRootForBarePath(roots, project.activeRootId);
      candidate = joinRootRelative(base.path, rel, platform, preserveWhitespace);
    }
  }

  if (!candidate || !isAbsolutePath(candidate, platform)) {
    return { error: "invalid_path" };
  }

  const containingRoot = longestMatchingRoot(candidate, roots, platform, preserveWhitespace);
  if (!containingRoot) {
    return { error: "outside_roots" };
  }

  return {
    absolutePath: candidate,
    rootId: containingRoot.id,
  };
}

/** An exact root-relative path under a specific attached folder (never `@label/`-qualified, never trimmed). */
export type ExactRootAddress = {
  readonly kind: "exact";
  readonly rootId: string;
  readonly path: string;
};

/** A display or prose path that may carry a `@label/` prefix or need root resolution. */
export type DisplaySourcePath = {
  readonly kind: "display";
  readonly path: string;
  readonly activeRootId?: string;
};

export type SourcePathAddress = ExactRootAddress | DisplaySourcePath;

export function exactRootAddress(rootId: string, path: string): ExactRootAddress {
  return { kind: "exact", rootId, path };
}

export function displaySourcePath(path: string, activeRootId?: string): DisplaySourcePath {
  return activeRootId ? { kind: "display", path, activeRootId } : { kind: "display", path };
}

/**
 * Converts a wire field documented as `@label/`-qualified for non-primary roots
 * (e.g. `MessageContentPart.path` for `path_file`/`path_folder`) into an exact
 * root address. Strips `@label/` only when it matches the label of `rootId`
 * itself and that root is non-primary.
 */
export function exactAddressFromQualifiedWirePath(
  rootId: string,
  wirePath: string,
  roots: readonly ResolveProjectRoot[],
): ExactRootAddress | null {
  const rid = rootId.trim();
  if (!rid || !wirePath) return null;
  const root = roots.find((candidate) => candidate.id === rid);
  if (!root) return exactRootAddress(rid, wirePath);
  const label = root.label?.trim();
  if (!root.is_primary && label) {
    const prefix = `@${label}/`;
    if (wirePath.toLowerCase().startsWith(prefix.toLowerCase())) {
      const stripped = wirePath.slice(prefix.length);
      return exactRootAddress(rid, stripped || ".");
    }
    if (wirePath.toLowerCase() === `@${label.toLowerCase()}`) {
      return exactRootAddress(rid, ".");
    }
  }
  return exactRootAddress(rid, wirePath);
}

/** Resolves an exact root-relative path under a known root without trimming or `@label` parsing. */
export function resolveExactRootPath(
  root: ResolveProjectRoot,
  address: ExactRootAddress,
  platform: TauriPlatform | null = tauriPlatform(),
): ResolveProjectFileResult {
  if (!root.id?.trim() || !root.path?.trim()) return { error: "no_roots" };
  const relPath = address.path;
  if (!relPath) return { error: "empty_path" };
  const candidate = isAbsolutePath(relPath, platform)
    ? normalizePathForJail(relPath, platform)
    : joinRootRelative(root.path, relPath === "." ? "" : relPath, platform);
  if (!candidate || !isAbsolutePath(candidate, platform)) {
    return { error: "invalid_path" };
  }
  if (!pathIsUnderProjectRoots(candidate, [root.path], platform)) {
    return { error: "outside_roots" };
  }
  return { absolutePath: candidate, rootId: root.id };
}

/**
 * Resolves a host-originated path (such as a search hit or stamped provenance)
 * without trimming or `@label` parsing when a root is known or the path is exact.
 */
export function resolveExactProjectFile(
  project: ResolveProjectFileInput,
  path: string,
  rootId?: string,
  platform: TauriPlatform | null = tauriPlatform(),
): ResolveProjectFileResult {
  const roots = project.roots.filter(
    (r) => typeof r.id === "string" && r.id.trim() && typeof r.path === "string" && r.path.trim(),
  );
  if (roots.length === 0) return { error: "no_roots" };
  if (!path) return { error: "empty_path" };
  const pinnedId = rootId?.trim();
  if (pinnedId) {
    const pinned = roots.find((r) => r.id === pinnedId);
    return pinned
      ? resolveExactRootPath(pinned, exactRootAddress(pinned.id, path), platform)
      : { error: "outside_roots" };
  }
  if (isAbsolutePath(path, platform)) {
    const candidate = normalizePathForJail(path, platform);
    const containingRoot = longestMatchingRoot(candidate, roots, platform);
    if (!containingRoot) return { error: "outside_roots" };
    return { absolutePath: candidate, rootId: containingRoot.id };
  }
  const base = baseRootForBarePath(roots, project.activeRootId);
  return resolveExactRootPath(base, exactRootAddress(base.id, path), platform);
}

/** Relative paths use forward slashes; the root itself is ".". */
export function relativeUnderRoot(
  absolutePath: string,
  rootAbs: string,
  platform: TauriPlatform | null = tauriPlatform(),
  opts?: { preserveWhitespace?: boolean },
): string | null {
  const preserveWhitespace = opts?.preserveWhitespace === true;
  if (!pathIsUnderProjectRoots(absolutePath, [rootAbs], platform, preserveWhitespace)) {
    return null;
  }
  const abs = normalizePathForJail(absolutePath, platform, preserveWhitespace);
  const root = normalizePathForJail(rootAbs, platform);
  const windows = platform === TAURI_PLATFORM.WINDOWS;
  const equal = windows
    ? abs.toLowerCase() === root.toLowerCase()
    : abs === root;
  if (equal) return ".";
  const sep = windows ? "\\" : "/";
  const prefix = root.endsWith(sep) ? root : `${root}${sep}`;
  const rel = abs.slice(prefix.length);
  return windows ? rel.replace(/\\/g, "/") : rel;
}
