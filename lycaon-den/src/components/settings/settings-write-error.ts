import { createContext, getOwner, onCleanup, useContext } from "solid-js";
import { LycaonApiError } from "../../api/http.ts";
import { APP_SCOPE } from "../../notices/notice-scope.ts";
import { publishNotice } from "../../notices/notice-store.ts";
import { BackendTransportError } from "../../platform/connection/request-connectivity.ts";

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

function isAbortError(err: unknown): boolean {
  if (err == null || typeof err !== "object") return false;
  return (err as { name?: unknown }).name === "AbortError";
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
  return `${prefix}:${setting}`;
}

export function formatSettingsWriteError(err: unknown, fallback?: string): string {
  if (err instanceof Error && err.message.trim()) return err.message;
  if (typeof err === "string" && err.trim()) return err;
  return fallback ?? String(err);
}

export type SettingsWritePhase = "write" | "unconfirmed" | "reload";

export type SettingsInlineReporter = (
  message: string,
  err: unknown,
  phase: SettingsWritePhase,
) => void;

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
  showInline?: SettingsInlineReporter;
  /** Default write-error formatter (defaults to `formatSettingsWriteError`). */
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
  /** Marks that the host answered before the caller threw a domain error. */
  readonly markAnswered: () => void;
}

type SettingsWriteRunBase<T, C = unknown> = {
  /** Human-readable name of the setting or write action. */
  setting: string;
  /** Performs the settings write using the captured start context. */
  write: (attempt: SettingsWriteAttempt<C>) => Promise<T>;
  /**
   * Optional reload to run after `write` succeeds when connection and project
   * are unchanged and no later save superseded this one.
   * Failures are never swallowed: they report that the page could not be refreshed.
   */
  reload?: (result: T, attempt: SettingsWriteAttempt<C>) => Promise<unknown>;
  /** Caller-managed supersession predicate (e.g. a queued save epoch). */
  isSuperseded?: () => boolean;
  /** Explicit user cancellation predicate (not connection replacement). */
  isCancelled?: () => boolean;
  /** Override inline visibility for this specific write (e.g. modal still open). */
  isVisible?: () => boolean;
  /** Override write-error formatter for this specific write. */
  formatError?: (err: unknown) => string;
  /** Optional custom notice title for a write failure. */
  title?: string;
  /**
   * Puts host data back after a failed write, e.g. an optimistic value or a reload made on
   * a conflict. Like `onSuccess` it runs only when connection and project match and no later
   * save superseded this one, because the data belongs to the connection it was read from.
   */
  rollback?: (err: unknown, attempt: SettingsWriteAttempt<C>) => void;
  /**
   * Always called on write failure before reporting, also on a replaced connection. For the
   * caller's own state (busy marks, the captured error), never for host data: use `rollback`.
   */
  onError?: (err: unknown, attempt: SettingsWriteAttempt<C>) => void;
  /** Called after `write` succeeds when connection and project match and not superseded. */
  onSuccess?: (result: T, attempt: SettingsWriteAttempt<C>) => void;
  /** Always called after write and any reload settle, even if a callback throws. */
  onFinally?: (attempt: SettingsWriteAttempt<C>) => void;
};

export type SettingsWriteRun<
  T,
  C = unknown,
  RequireInline extends boolean = true,
> = SettingsWriteRunBase<T, C> &
  (RequireInline extends true
    ? { /** Inline error display for this write. */ showInline: SettingsInlineReporter }
    : { /** Override inline display for this specific write. */ showInline?: SettingsInlineReporter });

export interface SettingsWriter<C = unknown, RequireInline extends boolean = true> {
  readonly isMounted: () => boolean;
  run<T>(spec: SettingsWriteRun<T, C, RequireInline>): Promise<T | undefined>;
}

/**
 * Owns the start and outcome reporting of every settings write:
 * - Captures connection, project, and page lifetime when a write starts.
 * - Silent only when the caller explicitly marks the write cancelled or superseded.
 * - An unconfirmed write (abort or replaced connection without a host answer) reports
 *   "Could not confirm that <setting> was saved" with detail, even while open.
 * - A host error or post-answer caller error reports the real reason even if the connection changed.
 * - A failed reload after a good save reports that the page could not be refreshed using the reload error.
 * - `onSuccess` and `reload` run when connection and project match and not superseded (even after page close).
 * - After a failed write `onError` always runs; `rollback` runs under the conditions of `onSuccess`.
 * - Throwing callbacks are caught and reported, `onFinally` always runs, and `run()` never rejects.
 * - Notice identity includes the setting unchanged so distinct settings never overwrite one another.
 */
export function createSettingsWriter<C = unknown>(
  ctx: SettingsWriteContext<C> & { showInline: SettingsInlineReporter },
): SettingsWriter<C, false>;
export function createSettingsWriter<C = unknown>(
  ctx?: SettingsWriteContext<C> & { showInline?: undefined },
): SettingsWriter<C, true>;
export function createSettingsWriter<C = unknown>(
  ctx: SettingsWriteContext<C> = {},
): SettingsWriter<C, boolean> {
  const mounted =
    ctx.surface === "stage"
      ? useSettingsErrorVisible(ctx.isMounted)
      : (ctx.isMounted ?? createMountedGuard());

  function run<T>(spec: SettingsWriteRun<T, C, false>): Promise<T | undefined> {
    const startClient = (ctx.client ? ctx.client() : undefined) as C;
    const startProjectId = ctx.projectId ? ctx.projectId() : undefined;
    let answeredByCaller = false;

    const sameClient = ctx.sameClient ?? ((a: C, b: C) => a === b);
    const isConnectionReplaced = () =>
      ctx.client !== undefined && startClient != null && !sameClient(ctx.client(), startClient);
    const isProjectChanged = () =>
      ctx.projectId !== undefined && ctx.projectId() !== startProjectId;
    const isSuperseded = () => Boolean(spec.isSuperseded?.());
    const isSameTarget = () =>
      !isConnectionReplaced() && !isProjectChanged() && !isSuperseded();
    const isCurrent = () => mounted() && isSameTarget();

    const attempt: SettingsWriteAttempt<C> = {
      client: startClient,
      projectId: startProjectId,
      isMounted: mounted,
      isConnectionReplaced,
      isProjectChanged,
      isSuperseded,
      isCurrent,
      markAnswered: () => {
        answeredByCaller = true;
      },
    };

    const showInline = spec.showInline ?? ctx.showInline;
    const formatWriteError =
      spec.formatError ?? ctx.formatError ?? ((err: unknown) => formatSettingsWriteError(err));
    const isSurfaceVisible = () =>
      (spec.isVisible ? spec.isVisible() : mounted()) && !isProjectChanged();

    const reportOutcome = (phase: "write" | "reload", err: unknown, fromCallback = false) => {
      if (isSuperseded() || spec.isCancelled?.()) {
        return;
      }
      if (phase === "write") {
        const detail = fromCallback ? formatSettingsWriteError(err) : formatWriteError(err);
        const answered = fromCallback || answeredByCaller || err instanceof LycaonApiError;
        const unconfirmed =
          !answered &&
          (isAbortError(err) || err instanceof BackendTransportError || isConnectionReplaced());
        if (unconfirmed) {
          const title = `Could not confirm that ${spec.setting} was saved`;
          const text = detail ? `${title}: ${detail}` : title;
          if (isSurfaceVisible() && showInline) {
            showInline(text, err, "unconfirmed");
            return;
          }
          publishNotice(
            {
              code: settingsWriteNoticeCode(spec.setting, "unconfirmed"),
              severity: "error",
              title,
              message: detail,
            },
            APP_SCOPE,
          );
          return;
        }
        if (isSurfaceVisible() && showInline) {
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

      const detail = formatSettingsWriteError(err);
      const title = `Saved ${spec.setting}, but the page could not be refreshed`;
      const text = detail ? `${title}: ${detail}` : title;
      if (isSurfaceVisible() && showInline) {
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

    const runFinally = (phase: "write" | "reload") => {
      try {
        spec.onFinally?.(attempt);
      } catch (finallyErr) {
        try {
          reportOutcome(phase, finallyErr, true);
        } catch {
          // Never let run() reject from a reporting failure.
        }
      }
    };

    const handleFailure = (err: unknown) => {
      for (const callback of [spec.onError, isSameTarget() ? spec.rollback : undefined]) {
        try {
          callback?.(err, attempt);
        } catch (callbackErr) {
          try {
            reportOutcome("write", callbackErr, true);
          } catch {
            // Preserve primary error reporting.
          }
        }
      }
      try {
        reportOutcome("write", err);
      } catch {
        // Never let run() reject.
      }
      runFinally("write");
      return undefined;
    };

    let writePromise: Promise<T>;
    try {
      writePromise = spec.write(attempt);
    } catch (err) {
      return Promise.resolve(handleFailure(err));
    }

    return writePromise.then(
      (result) => {
        if (!isSameTarget()) {
          runFinally("reload");
          return result;
        }
        try {
          spec.onSuccess?.(result, attempt);
        } catch (cbErr) {
          try {
            reportOutcome("reload", cbErr, true);
          } catch {
            // Never let run() reject.
          }
        }
        if (!spec.reload || !isSameTarget()) {
          runFinally("reload");
          return result;
        }
        let reloadPromise: Promise<unknown>;
        try {
          reloadPromise = spec.reload(result, attempt);
        } catch (reloadErr) {
          try {
            reportOutcome("reload", reloadErr);
          } catch {
            // Never let run() reject.
          }
          runFinally("reload");
          return result;
        }
        return reloadPromise.then(
          () => {
            runFinally("reload");
            return result;
          },
          (reloadErr) => {
            try {
              reportOutcome("reload", reloadErr);
            } catch {
              // Never let run() reject.
            }
            runFinally("reload");
            return result;
          },
        );
      },
      handleFailure,
    );
  }

  return { isMounted: mounted, run };
}

/**
 * Convenience helper for one-off settings writes outside a shared writer.
 * Requires an explicit `isMounted` guard or an active reactive owner.
 */
export function runSettingsWrite<T, C = unknown>(
  ctx: SettingsWriteContext<C> & { showInline: SettingsInlineReporter },
  spec: SettingsWriteRun<T, C, false>,
): Promise<T | undefined>;
export function runSettingsWrite<T, C = unknown>(
  ctx: SettingsWriteContext<C> & { showInline?: undefined },
  spec: SettingsWriteRun<T, C, true>,
): Promise<T | undefined>;
export function runSettingsWrite<T, C = unknown>(
  ctx: SettingsWriteContext<C>,
  spec: SettingsWriteRun<T, C, false>,
): Promise<T | undefined> {
  return createSettingsWriter(ctx as SettingsWriteContext<C> & { showInline: SettingsInlineReporter }).run(spec);
}
