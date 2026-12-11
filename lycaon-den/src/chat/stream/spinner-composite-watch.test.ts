// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from "vitest";

const capture = vi.hoisted(() => ({
  enabled: true,
  record: vi.fn<(event: string, detail: Record<string, unknown>) => void>(),
}));

const shell = vi.hoisted(() => ({
  invoke: vi.fn<(command: string, args?: unknown) => Promise<unknown>>(),
}));

vi.mock("@tauri-apps/api/core", () => ({ invoke: shell.invoke }));

vi.mock("./den-main-thread-perf.ts", () => ({
  isPerfCaptureEnabled: () => capture.enabled,
  recordPerfDiagnostic: capture.record,
  recentPerfTrail: () => "composer-resize@-40",
}));

import {
  SPINNER_SAMPLE_MS,
  SPINNER_WATCH_START,
  judgeSpinnerSample,
  type HostConditions,
  type PageRect,
  type PreviousRead,
  type SpinnerRotation,
  type SpinnerSample,
} from "./spinner-composite-sample.ts";
import { registerComposerSpinner, type SpinnerWatchDeps } from "./spinner-composite-watch.ts";

const EXPECTED_LOSS_THRESHOLD = 3;

const RECT: PageRect = { x: 40, y: 600, width: 12, height: 12 };

const HOST: HostConditions = {
  kind: "macos",
  window_visible: true,
  miniaturized: false,
  key_window: true,
  app_active: true,
  screen_locked: false,
  thermal_state: "nominal",
  low_power_mode: false,
  memory_pressure: "normal",
};

function random(seed: number) {
  let state = seed;
  return (max: number) => {
    state = (state * 48271) % 2147483647;
    return state % max;
  };
}

const turning = (kind: "first" | "advanced" | "unjudged" | "frozen", degrees: number): SpinnerSample => ({
  cssRunning: true, visible: true, rotation: { kind, degrees }, roundTripMs: 4,
});
const read = (rotation: SpinnerRotation): SpinnerSample => ({ cssRunning: true, visible: true, rotation, roundTripMs: 4 });
const IDLE: SpinnerSample = { cssRunning: false, visible: true, rotation: null, roundTripMs: null };
const HIDDEN: SpinnerSample = { cssRunning: true, visible: false, rotation: null, roundTripMs: null };
const MISSING = read({ kind: "missing", nearest: null, animated_layers: 0 });

type Generated = { samples: SpinnerSample[]; losses: number[]; recoveries: number[] };

/** Verdict sequences the shell could return, with the sample of each due loss and recovery record. */
function generate(seed: number): Generated {
  const next = random(seed);
  const kinds = ["frozen", "missing", "idle", "hidden", "outOfProcess", "unjudged", "split"] as const;
  const samples: SpinnerSample[] = [];
  const losses: number[] = [];
  const recoveries: number[] = [];
  let angle: number | null = null;
  let pending = false;
  const repeat = (sample: SpinnerSample, length: number) => {
    for (let i = 0; i < length; i++) samples.push(sample);
  };
  const stall = (start: number, length: number) => {
    if (pending || length < EXPECTED_LOSS_THRESHOLD) return;
    losses.push(start + EXPECTED_LOSS_THRESHOLD - 1);
    pending = true;
  };
  const rotate = (length: number) => {
    for (let i = 0; i < length; i++) {
      // The shell answers `first` when it was given no previous angle.
      const kind = angle === null ? "first" : "advanced";
      if (kind === "advanced" && pending) {
        recoveries.push(samples.length);
        pending = false;
      }
      angle = next(360) - 179;
      samples.push(turning(kind, angle));
    }
  };
  for (let i = 0, count = 1 + next(6); i < count; i++) {
    rotate(2 + next(5));
    const kind = kinds[next(kinds.length)]!;
    const length = 1 + next(6);
    const start = samples.length;
    switch (kind) {
      case "frozen":
        repeat(turning("frozen", angle ?? 0), length);
        stall(start, length);
        break;
      case "missing":
        repeat(MISSING, length);
        angle = null;
        stall(start, length);
        break;
      case "unjudged":
        // Reads off the cadence are fresh references; they neither stall nor recover.
        angle = next(360) - 179;
        repeat(turning("unjudged", angle), length);
        break;
      case "split": {
        // A pause between two short runs is not one stall; without rotation between them, one stall records once.
        const after = 1 + next(4);
        repeat(MISSING, length);
        samples.push(IDLE);
        repeat(MISSING, after);
        angle = null;
        stall(start, length);
        stall(start + length + 1, after);
        break;
      }
      default:
        repeat(kind === "idle" ? IDLE : kind === "hidden" ? HIDDEN : read({ kind: "outOfProcess" }), length);
        angle = null;
    }
  }
  // Some sequences end in a stall that never recovers.
  if (next(3) === 0) {
    rotate(2);
    const start = samples.length;
    repeat(turning("frozen", angle ?? 0), EXPECTED_LOSS_THRESHOLD + next(3));
    stall(start, EXPECTED_LOSS_THRESHOLD);
  } else {
    rotate(2);
  }
  return { samples, losses, recoveries };
}

function fold(samples: readonly SpinnerSample[]) {
  let state = SPINNER_WATCH_START;
  const losses: number[] = [];
  const recoveries: number[] = [];
  const previous: (number | null)[] = [];
  samples.forEach((sample, index) => {
    previous.push(state.previousAngle);
    const step = judgeSpinnerSample(state, sample);
    state = step.state;
    if (step.record === "spinner-composite-lost") losses.push(index);
    if (step.record === "spinner-composite-recovered") recoveries.push(index);
  });
  return { losses, recoveries, previous };
}

const SEEDS = Array.from({ length: 400 }, (_, i) => i + 1);

describe("spinner composite judgment", () => {
  it("records one loss per run of lost verdicts reaching the threshold, and one recovery when rotation resumes", () => {
    for (const seed of SEEDS) {
      const generated = generate(seed);
      const { losses, recoveries } = fold(generated.samples);
      expect({ losses, recoveries }, `seed ${seed}`).toEqual({
        losses: generated.losses,
        recoveries: generated.recoveries,
      });
      expect(recoveries.length, `seed ${seed}`).toBeLessThanOrEqual(losses.length);
    }
  });

  it("passes the shell back the angle it presented last, and none after a reset or a missing layer", () => {
    for (const seed of SEEDS.slice(0, 100)) {
      const { samples } = generate(seed);
      const { previous } = fold(samples);
      previous.forEach((angle, index) => {
        const before = samples[index - 1]?.rotation;
        expect(angle, `seed ${seed} sample ${index}`).toBe(before && "degrees" in before ? before.degrees : null);
      });
    }
  });

  it("stops judging where the shell reads no composited layers", () => {
    const step = judgeSpinnerSample(SPINNER_WATCH_START, read({ kind: "unsupported" }));
    expect(step).toMatchObject({ verdict: "unsupported", record: null });
  });
});

describe("registered composer spinner", () => {
  let ticks: (() => void) | null;
  let stops: number;
  let clock: number;
  let reads: { rect: PageRect; previous: PreviousRead | null }[];
  let answers: SpinnerRotation[];
  let running: boolean;

  const deps: SpinnerWatchDeps = {
    every: (ms, tick) => {
      expect(ms).toBe(SPINNER_SAMPLE_MS);
      ticks = tick;
      return () => {
        stops++;
        ticks = null;
      };
    },
    now: () => clock,
    read: (rect, previous) => {
      reads.push({ rect, previous });
      clock += 7;
      return Promise.resolve(answers.shift() ?? { kind: "missing", nearest: null, animated_layers: 0 });
    },
    hostConditions: () => Promise.resolve(HOST),
  };

  async function settle() {
    for (let i = 0; i < 4; i++) await Promise.resolve();
  }

  async function sampleTicks(count: number) {
    for (let i = 0; i < count; i++) {
      clock += SPINNER_SAMPLE_MS;
      ticks?.();
      await settle();
    }
  }

  function spinner(): HTMLElement {
    document.body.innerHTML = `<footer class="den-composer"><div class="den-composer-body">
      <p class="den-composer-activity"><span id="spinner"></span><span class="den-composer-activity-label">Waiting</span></p>
      <div class="den-composer-chrome-slot" data-slot="checkpoint"></div>
      <p data-testid="composer-pause-hint"></p></div></footer>`;
    const el = document.getElementById("spinner")!;
    el.getAnimations = () => (running ? [{ playState: "running", currentTime: clock * 0.5 } as unknown as Animation] : []);
    el.getBoundingClientRect = () => ({ ...RECT }) as DOMRect;
    return el;
  }

  function setVisible(visible: boolean) {
    Object.defineProperty(document, "visibilityState", { value: visible ? "visible" : "hidden", configurable: true });
  }

  beforeEach(() => {
    capture.enabled = true;
    capture.record.mockClear();
    ticks = null;
    stops = 0;
    clock = 1000;
    reads = [];
    answers = [];
    running = true;
    setVisible(true);
  });

  it("records every loss and recovery of generated sequences with the element, verdict, host and round trip facts", async () => {
    let lastMount = 0;
    for (const seed of SEEDS.slice(0, 60)) {
      const generated = generate(seed);
      capture.record.mockClear();
      const unregister = registerComposerSpinner(spinner(), deps);
      for (const sample of generated.samples) {
        running = sample.cssRunning;
        setVisible(sample.visible);
        if (sample.rotation) answers.push(sample.rotation);
        await sampleTicks(1);
      }
      unregister();
      const events = capture.record.mock.calls.map(([event]) => event);
      expect(events.filter((event) => event === "spinner-composite-lost"), `seed ${seed}`)
        .toHaveLength(generated.losses.length);
      expect(events.filter((event) => event === "spinner-composite-recovered"), `seed ${seed}`)
        .toHaveLength(generated.recoveries.length);
      for (const [event, detail] of capture.record.mock.calls) {
        expect(detail, `seed ${seed} ${event}`).toMatchObject({
          lost_samples: expect.any(Number),
          rotation: event === "spinner-composite-recovered" ? "advanced" : expect.stringMatching(/^(frozen|missing)$/),
          mount: expect.any(Number),
          element_samples: expect.any(Number),
          running_animations: 1,
          animation_time: expect.any(Number),
          round_trip_max_ms: 7,
          round_trip_last_ms: 7,
          host: "macos",
          thermal_state: "nominal",
          memory_pressure: "normal",
          window_visible: true,
        });
        expect(detail.lost_samples as number, `seed ${seed}`).toBeGreaterThanOrEqual(EXPECTED_LOSS_THRESHOLD);
        expect(detail.mount as number, `seed ${seed}`).toBeGreaterThan(lastMount);
      }
      if (capture.record.mock.calls.length) lastMount = capture.record.mock.calls[0]![1].mount as number;
    }
  });

  it("tells the shell the interval since its last read and the cadence it meant", async () => {
    registerComposerSpinner(spinner(), deps);
    answers = [{ kind: "first", degrees: 0 }, { kind: "advanced", degrees: 168 }, { kind: "advanced", degrees: -24 }];
    await sampleTicks(2);
    clock += 900;
    await sampleTicks(1);
    expect(reads.map((r) => r.previous)).toEqual([
      null,
      { degrees: 0, interval_ms: SPINNER_SAMPLE_MS + 7, cadence_ms: SPINNER_SAMPLE_MS },
      { degrees: 168, interval_ms: SPINNER_SAMPLE_MS + 7 + 900, cadence_ms: SPINNER_SAMPLE_MS },
    ]);
    expect(reads.every((r) => r.rect.x === RECT.x && r.rect.width === RECT.width)).toBe(true);
  });

  it("records the composer context once per stall and samples until unregistered", async () => {
    const unregister = registerComposerSpinner(spinner(), deps);
    answers = [{ kind: "first", degrees: 0 }, ...Array<SpinnerRotation>(EXPECTED_LOSS_THRESHOLD + 2).fill({ kind: "frozen", degrees: 0 })];
    await sampleTicks(answers.length);
    expect(capture.record).toHaveBeenCalledTimes(1);
    expect(capture.record.mock.calls[0]![1]).toMatchObject({
      visibility: "visible",
      focused: document.hasFocus(),
      chrome: "checkpoint,composer-pause-hint",
      activity: "Waiting",
      recent: "composer-resize@-40",
    });
    unregister();
    await sampleTicks(EXPECTED_LOSS_THRESHOLD);
    expect(stops).toBe(1);
    expect(capture.record).toHaveBeenCalledTimes(1);
  });

  it("records the host as unreadable when the shell cannot read it", async () => {
    registerComposerSpinner(spinner(), { ...deps, hostConditions: () => Promise.reject(new Error("closed")) });
    await sampleTicks(EXPECTED_LOSS_THRESHOLD);
    await settle();
    expect(capture.record.mock.calls[0]![1]).toMatchObject({ host: "unreadable" });
  });

  it("does not ask the shell while the CSS animation is idle", async () => {
    running = false;
    registerComposerSpinner(spinner(), deps);
    await sampleTicks(EXPECTED_LOSS_THRESHOLD + 2);
    expect({ reads: reads.length, records: capture.record.mock.calls.length }).toEqual({ reads: 0, records: 0 });
  });

  it("stops at the first unsupported verdict without recording", async () => {
    registerComposerSpinner(spinner(), deps);
    answers = [{ kind: "unsupported" }];
    await sampleTicks(EXPECTED_LOSS_THRESHOLD + 2);
    expect({ stops, reads: reads.length, records: capture.record.mock.calls.length }).toEqual({ stops: 1, reads: 1, records: 0 });
  });

  it("stops when the shell cannot be read", async () => {
    registerComposerSpinner(spinner(), {
      ...deps,
      read: (rect, previous) => {
        reads.push({ rect, previous });
        return Promise.reject(new Error("closed"));
      },
    });
    await sampleTicks(EXPECTED_LOSS_THRESHOLD + 2);
    expect({ stops, reads: reads.length, records: capture.record.mock.calls.length }).toEqual({ stops: 1, reads: 1, records: 0 });
  });

  it("does not sample while perf capture is off", async () => {
    capture.enabled = false;
    registerComposerSpinner(spinner(), deps);
    await sampleTicks(EXPECTED_LOSS_THRESHOLD + 2);
    expect({ ticking: ticks !== null, reads: reads.length }).toEqual({ ticking: false, reads: 0 });
  });

  it("asks the shell on its own interval for the spinner's box and stops where it reads no layers", async () => {
    vi.useFakeTimers();
    const tauri = window as unknown as { __TAURI_INTERNALS__?: object };
    tauri.__TAURI_INTERNALS__ = {};
    shell.invoke.mockReset();
    shell.invoke.mockResolvedValue({ kind: "unsupported" });
    try {
      registerComposerSpinner(spinner());
      await vi.advanceTimersByTimeAsync(SPINNER_SAMPLE_MS * 4);
      expect(shell.invoke.mock.calls).toEqual([["spinner_rotation", { rect: RECT, previous: null }]]);
      expect(capture.record).not.toHaveBeenCalled();
    } finally {
      delete tauri.__TAURI_INTERNALS__;
      vi.useRealTimers();
    }
  });

  it("reads the host conditions through the shell when it records", async () => {
    vi.useFakeTimers();
    const tauri = window as unknown as { __TAURI_INTERNALS__?: object };
    tauri.__TAURI_INTERNALS__ = {};
    shell.invoke.mockReset();
    shell.invoke.mockImplementation((command) =>
      Promise.resolve(command === "host_conditions" ? { kind: "unsupported" } : { kind: "missing", nearest: null, animated_layers: 2 }));
    try {
      registerComposerSpinner(spinner());
      await vi.advanceTimersByTimeAsync(SPINNER_SAMPLE_MS * EXPECTED_LOSS_THRESHOLD);
      expect(shell.invoke.mock.calls.filter(([command]) => command === "host_conditions")).toHaveLength(1);
      expect(capture.record.mock.calls[0]![1]).toMatchObject({ host: "unsupported", animated_layers: 2 });
    } finally {
      delete tauri.__TAURI_INTERNALS__;
      vi.useRealTimers();
    }
  });
});
