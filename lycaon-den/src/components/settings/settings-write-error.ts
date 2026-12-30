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
  if (!getOwner()) {
    throw new Error("createMountedGuard must be called inside a reactive owner");
  }
  let mounted = true;
  onCleanup(() => {
    mounted = false;
  });
  return () => mounted;
}

/**
 * Returns whether the surface displaying `settingsStore.state.error` is still
 * on screen. Inside SettingsStagePanel, follows the stage lifetime; in
 * standalone panel mounts without a stage, falls back to the panel lifetime.
 */
export function useSettingsErrorVisible(panelMounted?: () => boolean): () => boolean {
  if (!getOwner()) {
    if (panelMounted) return panelMounted;
    throw new Error("useSettingsErrorVisible must be called inside a reactive owner");
  }
  const host = useContext(SettingsErrorHostContext);
  if (host) return host.isMounted;
  return panelMounted ?? createMountedGuard();
}

export function isCancelledWriteError(err: unknown): boolean {
  if (err == null || typeof err !== "object") return false;
  const name = (err as { name?: unknown }).name;
  return name === "AbortError";
}

function normalizeSettingKey(setting: string): string {
  const slug = setting
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "_")
    .replace(/^_+|_+$/g, "");
  return slug || "unknown";
}

export function settingsWriteNoticeCode(
  setting: string,
  kind: "failed" | "unconfirmed" | "refresh" = "failed",
): string {
  const prefix =
    kind === "unconfirmed"
      ? "settings_write_unconfirmed"
      : kind === "refresh"
        ? "settings_refresh_failed"
        : "settings_write_failed";
  return `${prefix}:${normalizeSettingKey(setting)}`;
}

export function formatSettingsWriteError(err: unknown, fallback?: string): string {
  if (err instanceof Error && err.message.trim()) return err.message;
  if (typeof err === "string" && err.trim()) return err;
  return fallback ?? String(err);
}

export type SettingsWritePhase = "write" | "unconfirmed" | "reload";

export interface SettingsWriteContext<C = unknown> {
  /** Current connection/client accessor, captured when each write starts. */
  client?: () => C;
  /** Optional equality check for connection identity (defaults to `===`). */
  sameClient?: (a: C, b: C) => boolean;
  /** Current project or scope identity accessor, captured when each write starts. */
  projectId?: () => string | number | undefined;
  /**
   * Whether inline errors appear in the shared settings stage banner (`"stage"`)
   * or in a panel-local error slot (`"panel"`, default).
   */
  surface?: "panel" | "stage";
  /** Explicit mount guard when not using the reactive owner directly. */
  isMounted?: () => boolean;
  /** Default inline error display for this surface. */
  showInline?: (message: string, err: unknown, phase: SettingsWritePhase) => void;
  /** Default error formatter (defaults to `formatSettingsWriteError`). */
  formatError?: (err: unknown) => string;
}

export interface SettingsWriteAttempt<C = unknown> {
  /** Connection/client captured when the write started. */
  readonly client: C;
  /** Project/scope captured when the write started. */
  readonly projectId: string | number | undefined;
  /** True while the owning surface is still mounted. */
  readonly isMounted: () => boolean;
  /** True if the connection was replaced or cleared after the write started. */
  readonly isConnectionReplaced: () => boolean;
  /** True if the active project/scope changed after the write started. */
  readonly isProjectChanged: () => boolean;
  /** True if a newer write superseded this one. */
  readonly isSuperseded: () => boolean;
  /** True while mounted, same connection, same project, and not superseded. */
  readonly isCurrent: () => boolean;
}

export interface SettingsWriteRun<T, C = unknown> {
  /** Human-readable name of the setting or write action. */
  setting: string;
  /** Performs the settings write using the captured start context. */
  write: (attempt: SettingsWriteAttempt<C>) => Promise<T>;
  /**
   * Optional reload to run after `write` succeeds.
   * Failures are never swallowed: they report that the page could not be refreshed.
   */
  reload?: (result: T, attempt: SettingsWriteAttempt<C>) => Promise<unknown>;
  /**
   * When set, starting another write with the same key supersedes earlier
   * in-flight writes with that key so their failures stay silent.
   * Pass `true` to key by `setting`, or pass an explicit key string.
   */
  supersede?: boolean | string;
  /** Additional caller-managed supersession predicate (e.g. a queued save epoch). */
  isSuperseded?: () => boolean;
  /** Explicit user cancellation predicate (not connection replacement). */
  isCancelled?: () => boolean;
  /** Override inline visibility for this specific write (e.g. modal still open). */
  isVisible?: () => boolean;
  /** Override inline display for this specific write. */
  showInline?: (message: string, err: unknown, phase: SettingsWritePhase) => void;
  /** Override error formatter for this specific write. */
  formatError?: (err: unknown) => string;
  /** Optional custom notice title for a write failure. */
  title?: string;
  /** Called on write failure before reporting (e.g. to roll back optimistic UI). */
  onError?: (err: unknown, attempt: SettingsWriteAttempt<C>) => void;
  /** Called after `write` succeeds and before `reload`. */
  onSuccess?: (result: T, attempt: SettingsWriteAttempt<C>) => void;
  /** Called in `finally` after write and any reload settle. */
  onFinally?: (attempt: SettingsWriteAttempt<C>) => void;
}

export interface SettingsWriter<C = unknown> {
  readonly isMounted: () => boolean;
  run<T>(spec: SettingsWriteRun<T, C>): Promise<T | undefined>;
}

/**
 * Owns the start and outcome reporting of every settings write:
 * - Captures connection, project, and page lifetime when a write starts.
 * - Only explicit user cancellation, AbortError, or a superseding save stays silent.
 * - A replaced connection reports "Could not confirm that <setting> was saved" even while open.
 * - A failed reload after a good save reports that the page could not be refreshed.
 * - Notice identity includes the setting so concurrent failures never overwrite one another.
 */
export function createSettingsWriter<C = unknown>(
  ctx: SettingsWriteContext<C> = {},
): SettingsWriter<C> {
  const mounted =
    ctx.surface === "stage"
      ? useSettingsErrorVisible(ctx.isMounted)
      : (ctx.isMounted ?? createMountedGuard());
  const generations = new Map<string, number>();

  function run<T>(spec: SettingsWriteRun<T, C>): Promise<T | undefined> {
    const startClient = (ctx.client ? ctx.client() : undefined) as C;
    const startProjectId = ctx.projectId ? ctx.projectId() : undefined;
    const supersedeKey =
      spec.supersede === true
        ? spec.setting
        : typeof spec.supersede === "string"
          ? spec.supersede
          : undefined;
    let myGen = 0;
    if (supersedeKey !== undefined) {
      myGen = (generations.get(supersedeKey) ?? 0) + 1;
      generations.set(supersedeKey, myGen);
    }

    const sameClient = ctx.sameClient ?? ((a: C, b: C) => a === b);
    const isConnectionReplaced = () =>
      ctx.client !== undefined && startClient != null && !sameClient(ctx.client(), startClient);
    const isProjectChanged = () =>
      ctx.projectId !== undefined && ctx.projectId() !== startProjectId;
    const isSuperseded = () =>
      (supersedeKey !== undefined && generations.get(supersedeKey) !== myGen) ||
      Boolean(spec.isSuperseded?.());
    const isCurrent = () =>
      mounted() && !isConnectionReplaced() && !isProjectChanged() && !isSuperseded();

    const attempt: SettingsWriteAttempt<C> = {
      client: startClient,
      projectId: startProjectId,
      isMounted: mounted,
      isConnectionReplaced,
      isProjectChanged,
      isSuperseded,
      isCurrent,
    };

    const showInline = spec.showInline ?? ctx.showInline ?? (() => undefined);
    const formatError =
      spec.formatError ?? ctx.formatError ?? ((err: unknown) => formatSettingsWriteError(err));
    const isSurfaceVisible = () =>
      (spec.isVisible ? spec.isVisible() : mounted()) && !isProjectChanged();

    const reportOutcome = (phase: "write" | "reload", err: unknown) => {
      if (isSuperseded() || spec.isCancelled?.() || isCancelledWriteError(err)) {
        return;
      }
      const detail = formatError(err);
      if (phase === "write") {
        if (isConnectionReplaced()) {
          const text = `Could not confirm that ${spec.setting} was saved`;
          if (isSurfaceVisible()) {
            showInline(text, err, "unconfirmed");
            return;
          }
          publishNotice(
            {
              code: settingsWriteNoticeCode(spec.setting, "unconfirmed"),
              severity: "error",
              title: text,
              message: detail,
            },
            APP_SCOPE,
          );
          return;
        }
        if (isSurfaceVisible()) {
          showInline(detail, err, "write");
          return;
        }
        publishNotice(
          {
            code: settingsWriteNoticeCode(spec.setting, "failed"),
            severity: "error",
            title: spec.title ?? `Failed to save ${spec.setting}`,
            message: detail,
          },
          APP_SCOPE,
        );
        return;
      }

      const title = `Saved ${spec.setting}, but the page could not be refreshed`;
      const text = detail ? `${title}: ${detail}` : title;
      if (isSurfaceVisible()) {
        showInline(text, err, "reload");
        return;
      }
      publishNotice(
        {
          code: settingsWriteNoticeCode(spec.setting, "refresh"),
          severity: "error",
          title,
          message: detail,
        },
        APP_SCOPE,
      );
    };

    let writePromise: Promise<T>;
    try {
      writePromise = spec.write(attempt);
    } catch (err) {
      spec.onError?.(err, attempt);
      reportOutcome("write", err);
      spec.onFinally?.(attempt);
      return Promise.resolve(undefined);
    }

    return writePromise.then(
      (result) => {
        spec.onSuccess?.(result, attempt);
        if (!spec.reload || !isCurrent()) {
          spec.onFinally?.(attempt);
          return result;
        }
        let reloadPromise: Promise<unknown>;
        try {
          reloadPromise = spec.reload(result, attempt);
        } catch (reloadErr) {
          reportOutcome("reload", reloadErr);
          spec.onFinally?.(attempt);
          return result;
        }
        return reloadPromise.then(
          () => {
            spec.onFinally?.(attempt);
            return result;
          },
          (reloadErr) => {
            reportOutcome("reload", reloadErr);
            spec.onFinally?.(attempt);
            return result;
          },
        );
      },
      (err) => {
        spec.onError?.(err, attempt);
        reportOutcome("write", err);
        spec.onFinally?.(attempt);
        return undefined;
      },
    );
  }

  return { isMounted: mounted, run };
}

/**
 * Convenience helper for one-off settings writes outside a shared writer.
 * Requires an explicit `isMounted` guard or an active reactive owner.
 */
export function runSettingsWrite<T, C = unknown>(
  ctx: SettingsWriteContext<C>,
  spec: SettingsWriteRun<T, C>,
): Promise<T | undefined> {
  return createSettingsWriter(ctx).run(spec);
}
