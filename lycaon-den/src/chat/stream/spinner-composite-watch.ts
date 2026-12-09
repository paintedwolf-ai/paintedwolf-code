/**
 * While perf capture is on, compares the composer spinner's CSS animation with
 * the rotation the web view composites for it. It records when the composited
 * rotation stops while the CSS animation still runs, and again when it turns
 * again. The shell judges the rotation; this module counts its verdicts.
 */

import { invoke } from "@tauri-apps/api/core";

import { isTauriRuntime } from "../../platform/runtime.ts";
import {
  isPerfCaptureEnabled,
  recentPerfTrail,
  recordPerfDiagnostic,
  type PerfDetail,
} from "./den-main-thread-perf.ts";

export type PageRect = { x: number; y: number; width: number; height: number };

/** The angle seen at the previous read, and the time since it against the cadence. */
export type PreviousRead = { degrees: number; interval_ms: number; cadence_ms: number };

export type NearestLayer = { frame: PageRect; distance: number; degrees: number | null };

/** The shell's `spinner_rotation` verdict for a box against the previous read. */
export type SpinnerRotation =
  | { kind: "advanced"; degrees: number }
  | { kind: "first"; degrees: number }
  | { kind: "unjudged"; degrees: number }
  | { kind: "frozen"; degrees: number }
  | { kind: "missing"; nearest: NearestLayer | null; animated_layers: number }
  | { kind: "outOfProcess" }
  | { kind: "unsupported" };

/** The shell's `host_conditions`, read once per record. */
export type HostConditions =
  | {
    kind: "macos";
    window_visible: boolean;
    miniaturized: boolean;
    key_window: boolean;
    app_active: boolean;
    screen_locked: boolean | null;
    thermal_state: string;
    low_power_mode: boolean;
    memory_pressure: string;
  }
  | { kind: "unsupported" };

/** One tick; `rotation` is null when the spinner was not running and visible, so the shell was not asked. */
export type SpinnerSample = {
  cssRunning: boolean;
  visible: boolean;
  rotation: SpinnerRotation | null;
  /** The `spinner_rotation` round trip, when the shell was asked. */
  roundTripMs: number | null;
};

export type SpinnerWatchState = {
  /** The angle the shell last presented, passed back as the next read's previous angle. */
  previousAngle: number | null;
  lostRun: number;
  /** A loss was recorded and rotation has not been seen since. */
  recorded: boolean;
  /** The longest lost run since the loss was recorded, kept for its recovery record. */
  lastLostRun: number;
  /** The round trips over the latest lost run. */
  roundTripMax: number;
  roundTripLast: number;
};

/** `lost` samples count toward a stall; `first` is a fresh reference that neither counts nor clears it. */
export type SpinnerVerdict = "rotating" | "lost" | "reset" | "first" | "unsupported";

export type SpinnerRecord = "spinner-composite-lost" | "spinner-composite-recovered";

/** Consecutive lost samples that make a stall. */
export const SPINNER_LOST_SAMPLES = 3;

/** Not a multiple of the spinner's 0.75 s turn, so a running rotation presents a new angle each sample. */
export const SPINNER_SAMPLE_MS = 1100;

export const SPINNER_WATCH_START: SpinnerWatchState = {
  previousAngle: null,
  lostRun: 0,
  recorded: false,
  lastLostRun: 0,
  roundTripMax: 0,
  roundTripLast: 0,
};

/** Folds one sample into the watch; a record is due once per stall and once per recovery from it. */
export function judgeSpinnerSample(
  state: SpinnerWatchState,
  sample: SpinnerSample,
): { state: SpinnerWatchState; verdict: SpinnerVerdict; record: SpinnerRecord | null } {
  const rotation = sample.rotation;
  if (rotation?.kind === "unsupported") return { state, verdict: "unsupported", record: null };
  if (!sample.cssRunning || !sample.visible || !rotation || rotation.kind === "outOfProcess") {
    return { state: { ...state, previousAngle: null, lostRun: 0 }, verdict: "reset", record: null };
  }
  switch (rotation.kind) {
    case "first":
    case "unjudged":
      return { state: { ...state, previousAngle: rotation.degrees }, verdict: "first", record: null };
    case "advanced":
      return {
        state: { ...state, previousAngle: rotation.degrees, lostRun: 0, recorded: false },
        verdict: "rotating",
        record: state.recorded ? "spinner-composite-recovered" : null,
      };
    case "frozen":
    case "missing": {
      const lostRun = state.lostRun + 1;
      const roundTrip = sample.roundTripMs ?? 0;
      const roundTripMax = state.lostRun === 0 ? roundTrip : Math.max(state.roundTripMax, roundTrip);
      const record = lostRun >= SPINNER_LOST_SAMPLES && !state.recorded;
      return {
        state: {
          previousAngle: rotation.kind === "frozen" ? rotation.degrees : null,
          lostRun,
          recorded: state.recorded || record,
          lastLostRun: record ? lostRun : state.recorded ? Math.max(state.lastLostRun, lostRun) : state.lastLostRun,
          roundTripMax,
          roundTripLast: roundTrip,
        },
        verdict: "lost",
        record: record ? "spinner-composite-lost" : null,
      };
    }
  }
}

export type SpinnerWatchDeps = {
  /** Calls `tick` on every sampling tick until the returned stop runs. */
  every: (ms: number, tick: () => void) => () => void;
  now: () => number;
  read: (rect: PageRect, previous: PreviousRead | null) => Promise<SpinnerRotation>;
  hostConditions: () => Promise<HostConditions>;
};

function shellDeps(): SpinnerWatchDeps | null {
  if (!isTauriRuntime()) return null;
  return {
    every: (ms, tick) => {
      const timer = setInterval(tick, ms);
      return () => clearInterval(timer);
    },
    now: () => performance.now(),
    read: (rect, previous) => invoke<SpinnerRotation>("spinner_rotation", { rect, previous }),
    hostConditions: () => invoke<HostConditions>("host_conditions"),
  };
}

let mounts = 0;

function measureSpinner(el: HTMLElement) {
  const box = el.getBoundingClientRect();
  const rect = { x: box.x, y: box.y, width: box.width, height: box.height };
  const running = typeof el.getAnimations === "function"
    ? el.getAnimations().filter((animation) => animation.playState === "running")
    : [];
  return {
    rect,
    running,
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

function verdictFacts(rotation: SpinnerRotation): PerfDetail {
  switch (rotation.kind) {
    case "missing":
      return {
        rotation: rotation.kind,
        animated_layers: rotation.animated_layers,
        nearest_layer: rotation.nearest ? boxText(rotation.nearest.frame) : undefined,
        nearest_distance: rotation.nearest?.distance,
        nearest_degrees: rotation.nearest?.degrees ?? undefined,
      };
    case "outOfProcess":
    case "unsupported":
      return { rotation: rotation.kind };
    default:
      return { rotation: rotation.kind, degrees: rotation.degrees };
  }
}

function hostFacts(conditions: HostConditions | null): PerfDetail {
  if (!conditions) return { host: "unreadable" };
  if (conditions.kind === "unsupported") return { host: "unsupported" };
  const { kind, screen_locked, ...facts } = conditions;
  return { host: kind, screen_locked: screen_locked ?? undefined, ...facts };
}

type ElementFacts = {
  mount: number;
  element_samples: number;
  running_animations: number;
  animation_time: number | undefined;
};

/**
 * Watches `el` when perf capture is on as it mounts and the shell can read
 * composited layers. Returns the unregister call for when the spinner unmounts.
 */
export function registerComposerSpinner(
  el: HTMLElement,
  deps: SpinnerWatchDeps | null = shellDeps(),
): () => void {
  if (!deps || !isPerfCaptureEnabled()) return () => undefined;
  const mount = ++mounts;
  let ticks = 0;
  let lastReadAt: number | null = null;
  let state = SPINNER_WATCH_START;
  let reading = false;
  let stopped = false;
  let stopTicks = () => {};
  const unregister = () => {
    if (stopped) return;
    stopped = true;
    stopTicks();
  };
  const record = (event: SpinnerRecord, rect: PageRect, rotation: SpinnerRotation, element: ElementFacts) => {
    const detail: PerfDetail = {
      lost_samples: state.lastLostRun,
      ...verdictFacts(rotation),
      ...element,
      round_trip_max_ms: Math.round(state.roundTripMax),
      round_trip_last_ms: Math.round(state.roundTripLast),
      rect: boxText(rect),
      visibility: document.visibilityState,
      focused: document.hasFocus(),
      chrome: mountedChrome(el),
      activity: el.parentElement?.querySelector(".den-composer-activity-label")?.textContent ?? undefined,
      recent: recentPerfTrail(),
    };
    void deps.hostConditions().then(
      (conditions) => recordPerfDiagnostic(event, { ...detail, ...hostFacts(conditions) }),
      () => recordPerfDiagnostic(event, { ...detail, ...hostFacts(null) }),
    );
  };
  const fold = (sample: SpinnerSample, rect: PageRect, element: ElementFacts) => {
    const step = judgeSpinnerSample(state, sample);
    state = step.state;
    if (step.verdict === "unsupported") unregister();
    if (step.record && sample.rotation) record(step.record, rect, sample.rotation, element);
  };
  stopTicks = deps.every(SPINNER_SAMPLE_MS, () => {
    if (reading || stopped) return;
    ticks++;
    const { rect, running, visible } = measureSpinner(el);
    const time = running[0]?.currentTime;
    const element: ElementFacts = {
      mount,
      element_samples: ticks,
      running_animations: running.length,
      animation_time: typeof time === "number" ? Math.round(time) : undefined,
    };
    const cssRunning = running.length > 0;
    if (!cssRunning || !visible) {
      lastReadAt = null;
      fold({ cssRunning, visible, rotation: null, roundTripMs: null }, rect, element);
      return;
    }
    reading = true;
    const started = deps.now();
    // The interval lets the shell tell a frozen layer from reads that drifted off the cadence.
    const previous = state.previousAngle !== null && lastReadAt !== null
      ? { degrees: state.previousAngle, interval_ms: started - lastReadAt, cadence_ms: SPINNER_SAMPLE_MS }
      : null;
    lastReadAt = started;
    deps.read(rect, previous).then((rotation) => {
      reading = false;
      if (!stopped) fold({ cssRunning, visible, rotation, roundTripMs: deps.now() - started }, rect, element);
    }, unregister);
  });
  return unregister;
}
