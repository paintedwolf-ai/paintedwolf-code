// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from "vitest";

const capture = vi.hoisted(() => ({
  enabled: true,
  record: vi.fn<(event: string, detail: Record<string, unknown>) => void>(),
}));

const shell = vi.hoisted(() => ({
  invoke: vi.fn<(command: string, args: unknown) => Promise<unknown>>(),
}));

vi.mock("@tauri-apps/api/core", () => ({ invoke: shell.invoke }));

vi.mock("./den-main-thread-perf.ts", () => ({
  isPerfCaptureEnabled: () => capture.enabled,
  recordPerfDiagnostic: capture.record,
  recentPerfTrail: () => "composer-resize@-40",
}));

import {
  SPINNER_LOST_SAMPLES,
  SPINNER_SAMPLE_MS,
  SPINNER_WATCH_START,
  judgeSpinnerSample,
  registerComposerSpinner,
  type PageRect,
  type SpinnerRotation,
  type SpinnerSample,
} from "./spinner-composite-watch.ts";

const RECT: PageRect = { x: 40, y: 600, width: 12, height: 12 };

type Segment =
  | { kind: "rotating" | "frozen" | "missing" | "idle" | "hidden" | "outOfProcess"; length: number }
  | { kind: "split"; before: number; after: number };

function random(seed: number) {
  let state = seed;
  return (max: number) => {
    state = (state * 48271) % 2147483647;
    return state % max;
  };
}

const turning = (kind: "first" | "advanced" | "frozen", degrees: number): SpinnerSample => ({
  cssRunning: true, visible: true, rotation: { kind, degrees },
});
const read = (rotation: SpinnerRotation): SpinnerSample => ({ cssRunning: true, visible: true, rotation });
const IDLE: SpinnerSample = { cssRunning: false, visible: true, rotation: null };
const HIDDEN: SpinnerSample = { cssRunning: true, visible: false, rotation: null };
const MISSING = read({ kind: "missing", nearest: null });

/** Verdict sequences the shell could return, and the stalls they hold. */
function generate(seed: number): { samples: SpinnerSample[]; stalls: number; firstStallAt: number | null } {
  const next = random(seed);
  const kinds = ["frozen", "missing", "idle", "hidden", "outOfProcess", "split"] as const;
  const segments: Segment[] = [];
  for (let i = 0, count = 1 + next(6); i < count; i++) {
    segments.push({ kind: "rotating", length: 2 + next(5) });
    const kind = kinds[next(kinds.length)]!;
    segments.push(kind === "split"
      ? { kind, before: 1 + next(4), after: 1 + next(4) }
      : { kind, length: 1 + next(6) });
  }
  segments.push({ kind: "rotating", length: 2 });

  const samples: SpinnerSample[] = [];
  let angle: number | null = null;
  let stalls = 0;
  let firstStallAt: number | null = null;
  const repeat = (sample: SpinnerSample, length: number) => {
    for (let i = 0; i < length; i++) samples.push(sample);
  };
  const noteStall = (start: number, length: number) => {
    if (length < SPINNER_LOST_SAMPLES) return false;
    stalls++;
    firstStallAt ??= start + SPINNER_LOST_SAMPLES - 1;
    return true;
  };
  for (const segment of segments) {
    const start = samples.length;
    switch (segment.kind) {
      case "rotating":
        for (let i = 0; i < segment.length; i++) {
          // The shell answers `first` when it was given no previous angle.
          const kind = angle === null ? "first" : "advanced";
          angle = next(360) - 179;
          samples.push(turning(kind, angle));
        }
        break;
      case "frozen":
        repeat(turning("frozen", angle ?? 0), segment.length);
        noteStall(start, segment.length);
        break;
      case "missing":
        repeat(MISSING, segment.length);
        angle = null;
        noteStall(start, segment.length);
        break;
      case "idle":
      case "hidden":
      case "outOfProcess":
        repeat(segment.kind === "idle" ? IDLE : segment.kind === "hidden" ? HIDDEN : read({ kind: "outOfProcess" }), segment.length);
        angle = null;
        break;
      case "split":
        // A pause between two short runs is not one stall; without rotation between them, one stall records once.
        repeat(MISSING, segment.before);
        samples.push(IDLE);
        repeat(MISSING, segment.after);
        angle = null;
        if (!noteStall(start, segment.before)) noteStall(start + segment.before + 1, segment.after);
        break;
    }
  }
  return { samples, stalls, firstStallAt };
}

function fold(samples: readonly SpinnerSample[]) {
  let state = SPINNER_WATCH_START;
  const records: number[] = [];
  const previous: (number | null)[] = [];
  samples.forEach((sample, index) => {
    previous.push(state.previousAngle);
    const step = judgeSpinnerSample(state, sample);
    state = step.state;
    if (step.record) records.push(index);
  });
  return { records, previous };
}

describe("spinner composite judgment", () => {
  it("records once per run of lost verdicts reaching the threshold, and never otherwise", () => {
    for (let seed = 1; seed <= 400; seed++) {
      const { samples, stalls, firstStallAt } = generate(seed);
      const { records } = fold(samples);
      expect(records.length, `seed ${seed}`).toBe(stalls);
      expect(records[0] ?? null, `seed ${seed}`).toBe(firstStallAt);
    }
  });

  it("passes the shell back the angle it presented last, and none after a reset or a missing layer", () => {
    for (let seed = 1; seed <= 100; seed++) {
      const { samples } = generate(seed);
      const { previous } = fold(samples);
      previous.forEach((angle, index) => {
        const before = samples[index - 1]?.rotation;
        expect(angle, `seed ${seed} sample ${index}`).toBe(before && "degrees" in before ? before.degrees : null);
      });
    }
  });

  it("re-arms only when rotation resumes", () => {
    const stall = Array<SpinnerSample>(SPINNER_LOST_SAMPLES).fill(MISSING);
    expect(fold([...stall, IDLE, ...stall, IDLE, ...stall]).records).toHaveLength(1);
    expect(fold([...stall, turning("first", 0), turning("advanced", 168), ...stall]).records).toHaveLength(2);
  });

  it("stops judging where the shell reads no composited layers", () => {
    const step = judgeSpinnerSample(SPINNER_WATCH_START, read({ kind: "unsupported" }));
    expect(step).toMatchObject({ verdict: "unsupported", record: false });
  });
});

describe("registered composer spinner", () => {
  let ticks: (() => void) | null;
  let stops: number;
  let reads: { rect: PageRect; previous: number | null }[];
  let answers: SpinnerRotation[];
  let running: boolean;

  const deps = {
    every: (ms: number, tick: () => void) => {
      expect(ms).toBe(SPINNER_SAMPLE_MS);
      ticks = tick;
      return () => {
        stops++;
        ticks = null;
      };
    },
    read: (rect: PageRect, previous: number | null) => {
      reads.push({ rect, previous });
      return Promise.resolve(answers.shift() ?? { kind: "missing" as const, nearest: null });
    },
  };

  async function sampleTicks(count: number) {
    for (let i = 0; i < count; i++) {
      ticks?.();
      await Promise.resolve();
      await Promise.resolve();
    }
  }

  function spinner(): HTMLElement {
    document.body.innerHTML = `<footer class="den-composer"><div class="den-composer-body">
      <p class="den-composer-activity"><span id="spinner"></span><span class="den-composer-activity-label">Waiting</span></p>
      <div class="den-composer-chrome-slot" data-slot="checkpoint"></div>
      <p data-testid="composer-pause-hint"></p></div></footer>`;
    const el = document.getElementById("spinner")!;
    el.getAnimations = () => (running ? [{ playState: "running" } as unknown as Animation] : []);
    el.getBoundingClientRect = () => ({ ...RECT }) as DOMRect;
    return el;
  }

  beforeEach(() => {
    capture.enabled = true;
    capture.record.mockClear();
    ticks = null;
    stops = 0;
    reads = [];
    answers = [];
    running = true;
    Object.defineProperty(document, "visibilityState", { value: "visible", configurable: true });
  });

  it("records one stall with its page and composer context, and samples until unregistered", async () => {
    const el = spinner();
    const unregister = registerComposerSpinner(el, deps);
    answers = [
      { kind: "first", degrees: 0 },
      { kind: "advanced", degrees: 168 },
      ...Array<SpinnerRotation>(SPINNER_LOST_SAMPLES + 3).fill({ kind: "frozen", degrees: 168 }),
      { kind: "advanced", degrees: -24 },
    ];
    const sampled = answers.length;
    await sampleTicks(sampled);

    expect(reads.map((r) => r.previous)).toEqual([null, 0, ...Array<number>(SPINNER_LOST_SAMPLES + 4).fill(168)]);
    expect(reads.every((r) => r.rect.x === RECT.x && r.rect.width === RECT.width)).toBe(true);
    expect(capture.record).toHaveBeenCalledTimes(1);
    expect(capture.record.mock.calls[0]).toEqual(["spinner-composite-lost", expect.objectContaining({
      lost_samples: SPINNER_LOST_SAMPLES,
      rotation: "frozen",
      visibility: "visible",
      focused: document.hasFocus(),
      chrome: "checkpoint,composer-pause-hint",
      recent: "composer-resize@-40",
    })]);

    answers = Array<SpinnerRotation>(SPINNER_LOST_SAMPLES).fill({ kind: "missing", nearest: null });
    ticks?.();
    unregister();
    await sampleTicks(SPINNER_LOST_SAMPLES);
    expect(stops).toBe(1);
    expect(reads).toHaveLength(sampled + 1);
    expect(capture.record).toHaveBeenCalledTimes(1);
  });

  it("does not ask the shell while the CSS animation is idle", async () => {
    running = false;
    registerComposerSpinner(spinner(), deps);
    await sampleTicks(SPINNER_LOST_SAMPLES + 2);
    expect({ reads: reads.length, records: capture.record.mock.calls.length }).toEqual({ reads: 0, records: 0 });
  });

  it("stops at the first unsupported verdict without recording", async () => {
    registerComposerSpinner(spinner(), deps);
    answers = [{ kind: "unsupported" }];
    await sampleTicks(SPINNER_LOST_SAMPLES + 2);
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
    await sampleTicks(SPINNER_LOST_SAMPLES + 2);
    expect({ stops, reads: reads.length, records: capture.record.mock.calls.length }).toEqual({ stops: 1, reads: 1, records: 0 });
  });

  it("does not sample while perf capture is off", async () => {
    capture.enabled = false;
    registerComposerSpinner(spinner(), deps);
    await sampleTicks(SPINNER_LOST_SAMPLES + 2);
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
});
