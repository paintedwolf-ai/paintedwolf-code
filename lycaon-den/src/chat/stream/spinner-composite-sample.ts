export type PageRect = { x: number; y: number; width: number; height: number };

/** The angle seen at the previous read, and the time since it against the cadence. */
export type PreviousRead = { degrees: number; interval_ms: number; cadence_ms: number };

type NearestLayer = { frame: PageRect; distance: number; degrees: number | null };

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

type SpinnerWatchState = {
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
type SpinnerVerdict = "rotating" | "lost" | "reset" | "first" | "unsupported";

export type SpinnerRecord = "spinner-composite-lost" | "spinner-composite-recovered";

/** Consecutive lost samples that make a stall. */
const SPINNER_LOST_SAMPLES = 3;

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
