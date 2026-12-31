import { TAURI_PLATFORM } from "../../../shared/shell-vocabulary.generated.ts";
import { isTauriRuntime, tauriPlatform, type TauriPlatform } from "../runtime.ts";

export type RevealInFileManagerRejectReason =
  | "empty_path"
  | "not_absolute"
  | "outside_jail"
  | "spawn_failed"
  | "desktop_unavailable";

export type RevealInFileManagerResult =
  | { status: "revealed" }
  | { status: "rejected"; reason: RevealInFileManagerRejectReason };

export function isAbsolutePath(
  path: string,
  platform: TauriPlatform | null = tauriPlatform(),
): boolean {
  if (!path.trim()) return false;
  if (platform === TAURI_PLATFORM.WINDOWS) {
    return /^[a-zA-Z]:[\\/]/.test(path) || path.startsWith("\\\\");
  }
  return path.startsWith("/");
}

/** Writes a path with forward slashes. Only on Windows is a backslash a separator; elsewhere it belongs to the name. */
export function slashPath(path: string, platform: TauriPlatform | null = tauriPlatform()): string {
  return platform === TAURI_PLATFORM.WINDOWS ? path.replace(/\\/g, "/") : path;
}

/** Normalize paths for root comparison without resolving symbolic links. */
export function normalizePathForJail(
  path: string,
  platform: TauriPlatform | null = tauriPlatform(),
): string {
  const windows = platform === TAURI_PLATFORM.WINDOWS;
  const p = slashPath(path, platform);
  const unc = windows && p.startsWith("//");
  const parts = p.split("/").filter((seg) => seg.length > 0 && seg !== ".");
  const out: string[] = [];
  for (const seg of parts) {
    if (seg === "..") {
      if (out.length > 0) out.pop();
      continue;
    }
    out.push(seg);
  }

  if (windows) {
    if (unc) return `\\\\${out.join("\\")}`;
    if (out.length === 0) return "";
    // Preserve the drive root separator.
    if (out.length === 1 && /^[a-zA-Z]:$/.test(out[0]!)) {
      return `${out[0]}\\`;
    }
    return out.join("\\");
  }

  if (out.length === 0) return "/";
  return `/${out.join("/")}`;
}

/** Check whether an absolute path is within a project root. */
export function pathIsUnderProjectRoots(
  absolutePath: string,
  projectRoots: readonly string[],
  platform: TauriPlatform | null = tauriPlatform(),
): boolean {
  if (!isAbsolutePath(absolutePath, platform)) return false;
  const path = normalizePathForJail(absolutePath, platform);
  if (!path) return false;
  const windows = platform === TAURI_PLATFORM.WINDOWS;
  const cmp = (a: string, b: string) =>
    windows ? a.toLowerCase() === b.toLowerCase() : a === b;
  const starts = (full: string, prefix: string) =>
    windows
      ? full.toLowerCase().startsWith(prefix.toLowerCase())
      : full.startsWith(prefix);

  for (const rootRaw of projectRoots) {
    if (!isAbsolutePath(rootRaw, platform)) continue;
    const root = normalizePathForJail(rootRaw, platform);
    if (!root) continue;
    if (cmp(path, root)) return true;
    const sep = windows ? "\\" : "/";
    const prefix = root.endsWith(sep) ? root : `${root}${sep}`;
    if (starts(path, prefix)) return true;
  }
  return false;
}

export type RevealInFileManagerOptions = {
  platform?: TauriPlatform | null;
  isTauri?: boolean;
  projectId?: string;
  worktreeId?: string;
  invokeReveal?: (
    absolutePath: string,
    projectId: string,
    worktreeId?: string,
  ) => Promise<void>;
};

async function defaultInvokeReveal(
  absolutePath: string,
  projectId: string,
  worktreeId?: string,
): Promise<void> {
  const { invoke } = await import("@tauri-apps/api/core");
  await invoke("reveal_in_file_manager", {
    absolutePath,
    projectId,
    worktreeId,
  });
}

export async function revealInFileManager(
  absolutePath: string,
  projectRoots: readonly string[],
  options?: RevealInFileManagerOptions,
): Promise<RevealInFileManagerResult> {
  if (!absolutePath.trim()) {
    return { status: "rejected", reason: "empty_path" };
  }

  const platform =
    options?.platform !== undefined ? options.platform : tauriPlatform();
  if (!isAbsolutePath(absolutePath, platform)) {
    return { status: "rejected", reason: "not_absolute" };
  }
  if (!pathIsUnderProjectRoots(absolutePath, projectRoots, platform)) {
    return { status: "rejected", reason: "outside_jail" };
  }

  const tauri =
    options?.isTauri !== undefined ? options.isTauri : isTauriRuntime();

  if (!tauri) {
    return { status: "rejected", reason: "desktop_unavailable" };
  }

  const projectId = options?.projectId?.trim() ?? "";
  if (!projectId) {
    return { status: "rejected", reason: "outside_jail" };
  }

  const invokeReveal = options?.invokeReveal ?? defaultInvokeReveal;
  try {
    await invokeReveal(absolutePath, projectId, options?.worktreeId);
    return { status: "revealed" };
  } catch {
    return { status: "rejected", reason: "spawn_failed" };
  }
}

/**
 * Reveals an existing absolute path the person typed or pasted into search, even outside
 * project roots. Revealing only selects the item; opening it stays jailed to project roots.
 */
export async function revealTypedPathInFileManager(
  absolutePath: string,
  options?: Pick<RevealInFileManagerOptions, "platform" | "isTauri"> & {
    invokeReveal?: (absolutePath: string) => Promise<void>;
  },
): Promise<RevealInFileManagerResult> {
  if (!absolutePath.trim()) return { status: "rejected", reason: "empty_path" };
  const platform = options?.platform !== undefined ? options.platform : tauriPlatform();
  if (!isAbsolutePath(absolutePath, platform)) return { status: "rejected", reason: "not_absolute" };
  const tauri = options?.isTauri !== undefined ? options.isTauri : isTauriRuntime();
  if (!tauri) return { status: "rejected", reason: "desktop_unavailable" };
  const invokeReveal = options?.invokeReveal ?? (async (path: string) => {
    const { invoke } = await import("@tauri-apps/api/core");
    await invoke("reveal_typed_path_in_file_manager", { absolutePath: path });
  });
  try {
    await invokeReveal(absolutePath);
    return { status: "revealed" };
  } catch {
    return { status: "rejected", reason: "spawn_failed" };
  }
}
