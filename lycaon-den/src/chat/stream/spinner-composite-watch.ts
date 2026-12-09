/**
 * While perf capture is on, compares the composer spinner's CSS animation with
 * the rotation the web view composites for it, and records when the
 * composited rotation stops while the CSS animation still runs. The shell
 * judges the rotation; this module counts its verdicts.
 */

import { invoke } from "@tauri-apps/api/core";

import { isTauriRuntime } from "../../platform/runtime.ts";
import {
  isPerfCaptureEnabled,
  recentPerfTrail,
  recordPerfDiagnostic,
} from "./den-main-thread-perf.ts";

export type PageRect = { x: number; y: number; width: number; height: number };

/** The shell's `spinner_rotation` verdict for a box against the previous angle. */
export type SpinnerRotation =
  | { kind: "advanced"; degrees: number }
  | { kind: "first"; degrees: number }
  | { kind: "frozen"; degrees: number }
  /** `nearest` is the animated layer whose centre is closest to the box's. */
  | { kind: "missing"; nearest: PageRect | null }
  | { kind: "outOfProcess" }
  | { kind: "unsupported" };

/** One tick; `rotation` is null when the spinner was not running and visible, so the shell was not asked. */
export type SpinnerSample = {
  cssRunning: boolean;
  visible: boolean;
  rotation: SpinnerRotation | null;
};

export type SpinnerWatchState = {
  /** The angle the shell last presented, passed back as the next read's previous angle. */
  previousAngle: number | null;
  lostRun: number;
  recorded: boolean;
};

/** `lost` samples count toward a stall; `first` neither counts nor clears it. */
export type SpinnerVerdict = "rotating" | "lost" | "reset" | "first" | "unsupported";

/** Consecutive lost samples that make a stall. */
export const SPINNER_LOST_SAMPLES = 3;

/** Not a multiple of the spinner's 0.75 s turn, so a running rotation presents a new angle each sample. */
export const SPINNER_SAMPLE_MS = 1100;

export const SPINNER_WATCH_START: SpinnerWatchState = { previousAngle: null, lostRun: 0, recorded: false };

/** Folds one sample into the watch; `record` is true once per stall. */
export function judgeSpinnerSample(
  state: SpinnerWatchState,
  sample: SpinnerSample,
): { state: SpinnerWatchState; verdict: SpinnerVerdict; record: boolean } {
  const rotation = sample.rotation;
  if (rotation?.kind === "unsupported") return { state, verdict: "unsupported", record: false };
  if (!sample.cssRunning || !sample.visible || !rotation || rotation.kind === "outOfProcess") {
    return { state: { ...state, previousAngle: null, lostRun: 0 }, verdict: "reset", record: false };
  }
  switch (rotation.kind) {
    case "first":
      return { state: { ...state, previousAngle: rotation.degrees }, verdict: "first", record: false };
    case "advanced":
      return { state: { previousAngle: rotation.degrees, lostRun: 0, recorded: false }, verdict: "rotating", record: false };
    case "frozen":
    case "missing": {
      const lostRun = state.lostRun + 1;
      const record = lostRun >= SPINNER_LOST_SAMPLES && !state.recorded;
      return {
        state: {
          previousAngle: rotation.kind === "frozen" ? rotation.degrees : null,
          lostRun,
          recorded: state.recorded || record,
        },
        verdict: "lost",
        record,
      };
    }
  }
}

export type SpinnerWatchDeps = {
  /** Calls `tick` on every sampling tick until the returned stop runs. */
  every: (ms: number, tick: () => void) => () => void;
  read: (rect: PageRect, previous: number | null) => Promise<SpinnerRotation>;
};

function shellDeps(): SpinnerWatchDeps | null {
  if (!isTauriRuntime()) return null;
  return {
    every: (ms, tick) => {
      const timer = setInterval(tick, ms);
      return () => clearInterval(timer);
    },
    read: (rect, previous) => invoke<SpinnerRotation>("spinner_rotation", { rect, previous }),
  };
}

function measureSpinner(el: HTMLElement) {
  const box = el.getBoundingClientRect();
  const rect = { x: box.x, y: box.y, width: box.width, height: box.height };
  return {
    rect,
    cssRunning: typeof el.getAnimations === "function"
      && el.getAnimations().some((animation) => animation.playState === "running"),
    visible: el.isConnected && document.visibilityState === "visible" && rect.width > 0 && rect.height > 0,
  };
}

function mountedChrome(el: HTMLElement): string | undefined {
  const composer = el.closest(".den-composer");
  if (!composer) return undefined;
  const parts = [...composer.querySelectorAll("[data-slot], .den-composer-body > [data-testid]")]
    .map((node) => node.getAttribute("data-slot") ?? node.getAttribute("data-testid"))
    .filter((part): part is string => !!part);
  return parts.join(",") || undefined;
}

const boxText = (rect: PageRect) =>
  `${Math.round(rect.x)},${Math.round(rect.y)} ${Math.round(rect.width)}x${Math.round(rect.height)}`;

function lostDetail(el: HTMLElement, rect: PageRect, rotation: SpinnerRotation, state: SpinnerWatchState) {
  return {
    lost_samples: state.lostRun,
    rotation: rotation.kind,
    rect: boxText(rect),
    nearest_layer: rotation.kind === "missing" && rotation.nearest ? boxText(rotation.nearest) : undefined,
    visibility: document.visibilityState,
    focused: document.hasFocus(),
    chrome: mountedChrome(el),
    activity: el.parentElement?.querySelector(".den-composer-activity-label")?.textContent ?? undefined,
    recent: recentPerfTrail(),
  };
}

/**
 * Watches `el` when perf capture is on as it mounts and the shell can read
 * composited layers. Returns the unregister call for when the spinner unmounts.
 */
export function registerComposerSpinner(
  el: HTMLElement,
  deps: SpinnerWatchDeps | null = shellDeps(),
): () => void {
  if (!deps || !isPerfCaptureEnabled()) return () => undefined;
  let state = SPINNER_WATCH_START;
  let reading = false;
  let stopped = false;
  let stopTicks = () => {};
  const unregister = () => {
    if (stopped) return;
    stopped = true;
    stopTicks();
  };
  const fold = (sample: SpinnerSample, rect: PageRect) => {
    const step = judgeSpinnerSample(state, sample);
    state = step.state;
    if (step.verdict === "unsupported") unregister();
    if (step.record && sample.rotation) {
      recordPerfDiagnostic("spinner-composite-lost", lostDetail(el, rect, sample.rotation, state));
    }
  };
  stopTicks = deps.every(SPINNER_SAMPLE_MS, () => {
    if (reading || stopped) return;
    const { rect, cssRunning, visible } = measureSpinner(el);
    if (!cssRunning || !visible) {
      fold({ cssRunning, visible, rotation: null }, rect);
      return;
    }
    reading = true;
    deps.read(rect, state.previousAngle).then((rotation) => {
      reading = false;
      if (!stopped) fold({ cssRunning, visible, rotation }, rect);
    }, unregister);
  });
  return unregister;
}
