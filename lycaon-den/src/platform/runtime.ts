import { TAURI_PLATFORM, TAURI_PLATFORMS, type TauriPlatform } from "../../shared/shell-vocabulary.generated.ts";

export type { TauriPlatform };

/**
 * True inside the desktop webview. The build target alone does not count: a
 * browser on the Tauri dev server shares it but has no native window or IPC.
 */
export function isTauriRuntime(): boolean {
  return (
    typeof window !== "undefined" &&
    ("__TAURI_INTERNALS__" in window || "__TAURI__" in window)
  );
}

/**
 * Declared desktop target platform from the Tauri build environment, or null
 * when the host platform is undeclared or unrecognized.
 */
export function tauriPlatform(): TauriPlatform | null {
  const platform = import.meta.env.TAURI_ENV_PLATFORM;
  const configured = TAURI_PLATFORMS.find((value) => value === platform);
  return configured ?? null;
}

/**
 * Declared platform from host/build metadata, or null when unknown.
 * Never guesses platform identity from `navigator` substrings.
 */
export function detectedPlatform(): TauriPlatform | null {
  return tauriPlatform();
}

/** True when the target uses custom window chrome. */
export function usesCustomWindowChrome(): boolean {
  const platform = tauriPlatform();
  return platform === TAURI_PLATFORM.MACOS || platform === TAURI_PLATFORM.LINUX;
}

// Deep regions include descendant hits; interactive children block dragging.
export function tauriDragRegionProps(options?: {
  deep?: boolean;
}): Record<string, string> {
  return isTauriRuntime() && usesCustomWindowChrome()
    ? { "data-tauri-drag-region": options?.deep ? "deep" : "" }
    : {};
}

const TAURI_POLL_MS = 50;

/** Wait for desktop globals during bundled startup. */
export async function waitForTauriRuntime(
  timeoutMs = 5000,
): Promise<boolean> {
  if (isTauriRuntime()) return true;
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    await new Promise((resolve) => setTimeout(resolve, TAURI_POLL_MS));
    if (isTauriRuntime()) return true;
  }
  return isTauriRuntime();
}
