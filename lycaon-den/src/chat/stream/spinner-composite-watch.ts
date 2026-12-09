/**
 * While perf capture is on, compares the composer spinner's CSS animation with
 * the rotation the web view composites for it, and records when the
 * composited rotation goes missing while the CSS animation still runs.
 */

import { isTauriRuntime } from "../../platform/runtime.ts";
import {
  isPerfCaptureEnabled,
  recentPerfTrail,
  recordPerfDiagnostic,
} from "./den-main-thread-perf.ts";

export type PageRect = { x: number; y: number; width: number; height: number };

/** The shell's `composited_animations` facts for the calling window. */
export type CompositeFacts =
  | {
    kind: "layers";
    layers: { frame: PageRect; animationKeys: string[]; rotationDegrees: number | null }[];
  }
  | { kind: "outOfProcess" }
  | { kind: "unsupported" };

export type SpinnerSample = {
  cssRunning: boolean;
  visible: boolean;
  rect: PageRect;
  facts: CompositeFacts;
};

export type SpinnerWatchState = {
  previousAngle: number | null;
  lostRun: number;
  recorded: boolean;
};

/** `lost` samples count toward a stall; `unjudged` ones neither count nor clear it. */
export type SpinnerVerdict = "rotating" | "lost" | "reset" | "unjudged" | "unsupported";

/** Consecutive lost samples that make a stall. */
export const SPINNER_LOST_SAMPLES = 3;

/** Not a multiple of the spinner's 0.75 s turn, so a running rotation presents a new angle each sample. */
export const SPINNER_SAMPLE_MS = 1100;

const RECT_TOLERANCE_PX = 1;
const ANGLE_TOLERANCE_DEG = 1;

export const SPINNER_WATCH_START: SpinnerWatchState = { previousAngle: null, lostRun: 0, recorded: false };

function sameRect(a: PageRect, b: PageRect): boolean {
  return Math.abs(a.x - b.x) <= RECT_TOLERANCE_PX
    && Math.abs(a.y - b.y) <= RECT_TOLERANCE_PX
    && Math.abs(a.width - b.width) <= RECT_TOLERANCE_PX
    && Math.abs(a.height - b.height) <= RECT_TOLERANCE_PX;
}

function angleMoved(before: number, after: number): boolean {
  const delta = (((after - before) % 360) + 360) % 360;
  return Math.min(delta, 360 - delta) > ANGLE_TOLERANCE_DEG;
}

/** The composited rotation at the spinner's rect, or null when no layer there presents one. */
export function compositedAngle(sample: SpinnerSample): number | null {
  if (sample.facts.kind !== "layers") return null;
  const layer = sample.facts.layers.find((candidate) => sameRect(candidate.frame, sample.rect));
  return layer?.rotationDegrees ?? null;
}

/** Judges one sample; `record` is true once per stall. */
export function judgeSpinnerSample(
  state: SpinnerWatchState,
  sample: SpinnerSample,
): { state: SpinnerWatchState; verdict: SpinnerVerdict; record: boolean } {
  if (sample.facts.kind === "unsupported") return { state, verdict: "unsupported", record: false };
  if (!sample.cssRunning || !sample.visible || sample.facts.kind === "outOfProcess") {
    return { state: { ...state, previousAngle: null, lostRun: 0 }, verdict: "reset", record: false };
  }
  const angle = compositedAngle(sample);
  if (angle !== null && state.previousAngle === null) {
    return { state: { ...state, previousAngle: angle }, verdict: "unjudged", record: false };
  }
  if (angle !== null && state.previousAngle !== null && angleMoved(state.previousAngle, angle)) {
    return { state: { previousAngle: angle, lostRun: 0, recorded: false }, verdict: "rotating", record: false };
  }
  const lostRun = state.lostRun + 1;
  const record = lostRun >= SPINNER_LOST_SAMPLES && !state.recorded;
  return {
    state: { previousAngle: angle, lostRun, recorded: state.recorded || record },
    verdict: "lost",
    record,
  };
}

export type SpinnerWatchDeps = {
  /** Calls `tick` on every sampling tick until the returned stop runs. */
  every: (ms: number, tick: () => void) => () => void;
  read: () => Promise<CompositeFacts>;
};

function shellDeps(): SpinnerWatchDeps | null {
  if (!isTauriRuntime()) return null;
  return {
    every: (ms, tick) => {
      const timer = setInterval(tick, ms);
      return () => clearInterval(timer);
    },
    read: async () => {
      const { invoke } = await import("@tauri-apps/api/core");
      return invoke<CompositeFacts>("composited_animations");
    },
  };
}

function sampleSpinner(el: HTMLElement, facts: CompositeFacts): SpinnerSample {
  const box = el.getBoundingClientRect();
  const rect = { x: box.x, y: box.y, width: box.width, height: box.height };
  return {
    cssRunning: typeof el.getAnimations === "function"
      && el.getAnimations().some((animation) => animation.playState === "running"),
    visible: el.isConnected && document.visibilityState === "visible" && rect.width > 0 && rect.height > 0,
    rect,
    facts,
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

function lostDetail(el: HTMLElement, sample: SpinnerSample, state: SpinnerWatchState) {
  const { x, y, width, height } = sample.rect;
  return {
    lost_samples: state.lostRun,
    layer_at_rect: compositedAngle(sample) !== null,
    animated_layers: sample.facts.kind === "layers" ? sample.facts.layers.length : 0,
    rect: `${Math.round(x)},${Math.round(y)} ${Math.round(width)}x${Math.round(height)}`,
    visibility: document.visibilityState,
    focused: document.hasFocus(),
    chrome: mountedChrome(el),
    activity: el.parentElement?.querySelector(".den-composer-activity-label")?.textContent ?? undefined,
    recent: recentPerfTrail(),
  };
}

/**
 * Watches `el` while perf capture is on and the shell can read its composited
 * layers. Returns the unregister call for when the spinner unmounts.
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
  const judge = (facts: CompositeFacts) => {
    reading = false;
    if (stopped) return;
    const sample = sampleSpinner(el, facts);
    const step = judgeSpinnerSample(state, sample);
    state = step.state;
    if (step.verdict === "unsupported") unregister();
    if (step.record) recordPerfDiagnostic("spinner-composite-lost", lostDetail(el, sample, state));
  };
  stopTicks = deps.every(SPINNER_SAMPLE_MS, () => {
    if (reading || stopped) return;
    reading = true;
    deps.read().then(judge, unregister);
  });
  return unregister;
}
