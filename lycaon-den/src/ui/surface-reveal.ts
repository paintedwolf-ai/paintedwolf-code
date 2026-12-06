import {
  createMemo,
  createSignal,
  createEffect,
  untrack,
} from "solid-js";
import { usePresentationParticipant } from "./presentation-context.tsx";
import type { PreparationNotice } from "./presentation.ts";

export type SurfaceRevealOptions = {
  ready?: () => boolean;
  name?: string;
  participate?: boolean;
  notice?: () => PreparationNotice | null;
  /** Names of the unsettled conditions behind `ready`. */
  pending?: () => readonly string[];
  /** Lets a renderable failure settle preparation. */
  faulted?: () => boolean;
  deferInitialReveal?: boolean;
};

export type SurfaceReveal = {
  ready: () => boolean;
  animate: () => boolean;
  finishAnimation: () => void;
  reset: () => void;
};

/** Bounded fallback when a compositor or headless display stalls rAF VSync. */
const AFTER_PAINT_FALLBACK_MS = 120;

export function afterPaint(run: () => void): () => void {
  // Hidden windows may throttle animation frames.
  if (
    typeof document !== "undefined" &&
    document.visibilityState === "hidden"
  ) {
    const t = setTimeout(run, 0);
    return () => clearTimeout(t);
  }
  if (typeof requestAnimationFrame !== "function") {
    const t = setTimeout(run, 0);
    return () => clearTimeout(t);
  }
  let outer = 0;
  let inner = 0;
  let settled = false;
  let fallback: ReturnType<typeof setTimeout> | undefined;
  const finish = () => {
    if (settled) return;
    settled = true;
    if (fallback !== undefined) {
      clearTimeout(fallback);
      fallback = undefined;
    }
    cancelAnimationFrame(outer);
    cancelAnimationFrame(inner);
    run();
  };
  // Two frames separate preparation from publication; a bounded timer guarantees
  // surfaces still reveal when a compositor or headless display stalls rAF VSync.
  fallback = setTimeout(finish, AFTER_PAINT_FALLBACK_MS);
  outer = requestAnimationFrame(() => {
    inner = requestAnimationFrame(finish);
  });
  return () => {
    settled = true;
    if (fallback !== undefined) {
      clearTimeout(fallback);
      fallback = undefined;
    }
    cancelAnimationFrame(outer);
    cancelAnimationFrame(inner);
  };
}

/** Reveals ready content after a stable paint boundary. */
export function useSurfaceReveal(options: SurfaceRevealOptions = {}): SurfaceReveal {
  const contentReady = createMemo(() => options.ready?.() ?? true);
  // Ready content skips the initial transition unless deferred.
  const [state, setState] = createSignal({
    revealed: !options.deferInitialReveal && untrack(contentReady),
    animate: false,
    generation: 0,
  });
  const revealed = () => state().revealed;
  let cancelReveal: (() => void) | undefined;

  const clearReveal = () => {
    cancelReveal?.();
    cancelReveal = undefined;
  };

  const reset = () => {
    clearReveal();
    setState((current) => ({
      revealed: false,
      animate: false,
      // A pending reveal needs to restart even when it is already hidden.
      generation: current.generation + 1,
    }));
  };

  createEffect(
    () => !revealed() && contentReady() ? state().generation : undefined,
    (generation) => {
      if (generation === undefined) return;
      cancelReveal = afterPaint(() => {
        cancelReveal = undefined;
        // A child can withdraw readiness before the next paint.
        if (!untrack(contentReady)) return;
        setState((current) => current.generation === generation
          ? { ...current, animate: true, revealed: true }
          : current);
      });
      return clearReveal;
    },
  );

  if (options.participate !== false) usePresentationParticipant(
    options.name ?? "surface",
    createMemo(() => revealed() || contentReady() || Boolean(options.faulted?.())),
    { notice: options.notice, pending: options.pending },
  );

  return {
    ready: revealed,
    animate: () => state().animate,
    finishAnimation: () => setState((current) => ({ ...current, animate: false })),
    reset,
  };
}

/** Holds the mounted stage until the incoming surface is visible. */
export function useStageHandoff<T>(
  activeStage: () => T | null,
  incoming: () => { pending: boolean } | null,
  isIncomingSurface: () => boolean,
): () => T | null {
  return createMemo((previous: T | null | undefined): T | null => {
    const active = activeStage();
    if (active) return active;
    if (!isIncomingSurface() || !previous) return null;
    return incoming()?.pending !== false ? previous : null;
  });
}

/** Attributes for paint-gated stage roots. */
export function surfaceRevealDom(boot: SurfaceReveal): {
  classList: { "den-stage-boot": true; "den-enter-fade": boolean };
  "data-boot": "ready" | "pending";
  "aria-busy": boolean;
  "aria-hidden": boolean;
  inert: true | undefined;
  onAnimationEnd: (event: AnimationEvent) => void;
  onAnimationCancel: (event: AnimationEvent) => void;
} {
  const ready = boot.ready();
  const finishAnimation = (event: AnimationEvent) => {
    if (event.target === event.currentTarget && event.animationName === "den-enter-reveal") {
      boot.finishAnimation();
    }
  };
  return {
    classList: {
      "den-stage-boot": true,
      "den-enter-fade": boot.animate(),
    },
    "data-boot": ready ? "ready" : "pending",
    "aria-busy": !ready,
    "aria-hidden": !ready,
    inert: ready ? undefined : true,
    onAnimationEnd: finishAnimation,
    onAnimationCancel: finishAnimation,
  };
}
