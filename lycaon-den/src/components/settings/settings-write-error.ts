import { createContext, getOwner, onCleanup, useContext } from "solid-js";
import { APP_SCOPE } from "../../notices/notice-scope.ts";
import { publishNotice } from "../../notices/notice-store.ts";

export interface SettingsErrorHost {
  isMounted: () => boolean;
}

/**
 * Provided by SettingsStagePanel so writes that report into
 * `settingsStore.state.error` know whether the Settings / Project Settings
 * error banner is still on screen.
 */
export const SettingsErrorHostContext = createContext<SettingsErrorHost | null>(null);

/** Tracks whether the owning component/computation is still mounted. */
export function createMountedGuard(): () => boolean {
  let mounted = true;
  if (getOwner()) {
    onCleanup(() => {
      mounted = false;
    });
  }
  return () => mounted;
}

/**
 * Returns whether the surface displaying `settingsStore.state.error` is still
 * on screen. Inside SettingsStagePanel, follows the stage lifetime; in
 * standalone panel mounts without a stage, falls back to the panel lifetime.
 */
export function useSettingsErrorVisible(panelMounted?: () => boolean): () => boolean {
  const host = getOwner() ? useContext(SettingsErrorHostContext) : null;
  if (host) return host.isMounted;
  return panelMounted ?? createMountedGuard();
}

export function isCancelledWriteError(err: unknown): boolean {
  if (err == null || typeof err !== "object") return false;
  const name = (err as { name?: unknown }).name;
  return name === "AbortError";
}

export interface SettingsWriteErrorOptions {
  /** Human-readable name of the setting or write action. */
  setting: string;
  /** Formatted error detail to display. */
  message: string;
  /** Caught error, used to suppress explicit user/abort cancellations. */
  error?: unknown;
  /** Whether the inline error surface is still on screen. */
  isVisible: () => boolean;
  /** Displays the error inline when the surface is on screen. */
  showInline: (message: string) => void;
  /** True when a newer save of the same setting superseded this one. */
  superseded?: boolean;
  /** True when the user cancelled or the connection itself was replaced. */
  cancelled?: boolean;
  /** Optional custom title for the app notice (defaults to `Failed to save ${setting}`). */
  title?: string;
  /** Optional stable notice code (defaults to `settings_write_failed`). */
  code?: string;
}

/**
 * Owns reporting for every failed settings write:
 * - Superseded, cancelled, or connection-replaced writes stay silent.
 * - While the owning error surface is visible, reports only inline.
 * - Once the surface has closed, reports one app-scoped notice naming the setting.
 */
export function reportSettingsWriteError(opts: SettingsWriteErrorOptions): void {
  if (opts.superseded || opts.cancelled || isCancelledWriteError(opts.error)) {
    return;
  }
  if (opts.isVisible()) {
    opts.showInline(opts.message);
    return;
  }
  publishNotice(
    {
      code: opts.code ?? "settings_write_failed",
      severity: "error",
      title: opts.title ?? `Failed to save ${opts.setting}`,
      message: opts.message,
    },
    APP_SCOPE,
  );
}
