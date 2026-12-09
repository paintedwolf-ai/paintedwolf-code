// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from "vitest";

const capture = vi.hoisted(() => ({
  enabled: true,
  record: vi.fn<(event: string, detail: Record<string, unknown>) => void>(),
}));

const shell = vi.hoisted(() => ({
  invoke: vi.fn<(command: string) => Promise<unknown>>(),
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
  type CompositeFacts,
  type PageRect,
  type SpinnerSample,
} from "./spinner-composite-watch.ts";

const RECT: PageRect = { x: 40, y: 600, width: 12, height: 12 };
/** Degrees a 0.75 s turn advances per sampling tick. */
const STEP_DEG = ((SPINNER_SAMPLE_MS / 750) * 360) % 360;

type Segment =
  | { kind: "rotating" | "missing" | "frozen" | "idle" | "hidden" | "outOfProcess"; length: number }
  | { kind: "split"; before: number; after: number };

function random(seed: number) {
  let state = seed;
  return (max: number) => {
    state = (state * 1103515245 + 12345) % 2147483648;
    return state % max;
  };
}

function layerAt(angle: number): CompositeFacts {
  return {
    kind: "layers",
    layers: [
      { frame: { x: 300, y: 80, width: 12, height: 12 }, animationKeys: ["transform"], rotationDegrees: 10 },
      { frame: { ...RECT, x: RECT.x + 0.5 }, animationKeys: ["transform"], rotationDegrees: angle },
    ],
  };
}

const NO_LAYER: CompositeFacts = { kind: "layers", layers: [] };

/** Samples for each segment, and the stall count the sequence holds. */
function generate(seed: number): { samples: SpinnerSample[]; stalls: number; firstStallAt: number | null } {
  const next = random(seed);
  const kinds = ["missing", "frozen", "idle", "hidden", "outOfProcess", "split"] as const;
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
  let angle = next(360) - 179;
  let stalls = 0;
  let firstStallAt: number | null = null;
  const push = (sample: Omit<SpinnerSample, "rect">) => samples.push({ rect: RECT, ...sample });
  const lostRun = (length: number, missing: boolean) => {
    for (let i = 0; i < length; i++) {
      push({ cssRunning: true, visible: true, facts: missing ? NO_LAYER : layerAt(angle) });
    }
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
          angle = ((angle + STEP_DEG + 180) % 360) - 180;
          push({ cssRunning: true, visible: true, facts: layerAt(angle) });
        }
        break;
      case "missing":
      case "frozen":
        lostRun(segment.length, segment.kind === "missing");
        noteStall(start, segment.length);
        break;
      case "idle":
        for (let i = 0; i < segment.length; i++) push({ cssRunning: false, visible: true, facts: NO_LAYER });
        break;
      case "hidden":
        for (let i = 0; i < segment.length; i++) push({ cssRunning: true, visible: false, facts: NO_LAYER });
        break;
      case "outOfProcess":
        for (let i = 0; i < segment.length; i++) push({ cssRunning: true, visible: true, facts: { kind: "outOfProcess" } });
        break;
      case "split":
        // A pause between two short runs is not one stall; without rotation between them, one stall records once.
        lostRun(segment.before, true);
        push({ cssRunning: false, visible: true, facts: NO_LAYER });
        lostRun(segment.after, true);
        if (!noteStall(start, segment.before)) noteStall(start + segment.before + 1, segment.after);
        break;
    }
  }
  return { samples, stalls, firstStallAt };
}

function recordsOf(samples: readonly SpinnerSample[]): number[] {
  let state = SPINNER_WATCH_START;
  const records: number[] = [];
  samples.forEach((sample, index) => {
    const step = judgeSpinnerSample(state, sample);
    state = step.state;
    if (step.record) records.push(index);
  });
  return records;
}

describe("spinner composite judgment", () => {
  it("records once per run of lost samples reaching the threshold, and never otherwise", () => {
    for (let seed = 1; seed <= 400; seed++) {
      const { samples, stalls, firstStallAt } = generate(seed);
      const records = recordsOf(samples);
      expect(records.length, `seed ${seed}`).toBe(stalls);
      expect(records[0] ?? null, `seed ${seed}`).toBe(firstStallAt);
    }
  });

  it("re-arms only when rotation resumes", () => {
    const lost: SpinnerSample = { rect: RECT, cssRunning: true, visible: true, facts: NO_LAYER };
    const idle: SpinnerSample = { ...lost, cssRunning: false };
    const turning = (angle: number): SpinnerSample => ({ ...lost, facts: layerAt(angle) });
    const stall = Array<SpinnerSample>(SPINNER_LOST_SAMPLES).fill(lost);
    expect(recordsOf([...stall, idle, ...stall, idle, ...stall])).toHaveLength(1);
    expect(recordsOf([...stall, turning(0), turning(STEP_DEG), ...stall])).toHaveLength(2);
  });

  it("stops judging where the shell reads no composited layers", () => {
    const step = judgeSpinnerSample(SPINNER_WATCH_START, {
      rect: RECT, cssRunning: true, visible: true, facts: { kind: "unsupported" },
    });
    expect(step).toMatchObject({ verdict: "unsupported", record: false });
  });
});

describe("registered composer spinner", () => {
  let ticks: (() => void) | null;
  let stops: number;
  let reads: number;
  let facts: CompositeFacts[];

  const deps = {
    every: (ms: number, tick: () => void) => {
      expect(ms).toBe(SPINNER_SAMPLE_MS);
      ticks = tick;
      return () => {
        stops++;
        ticks = null;
      };
    },
    read: () => {
      reads++;
      return Promise.resolve(facts.shift() ?? NO_LAYER);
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
    el.getAnimations = () => [{ playState: "running" } as unknown as Animation];
    el.getBoundingClientRect = () => ({ ...RECT }) as DOMRect;
    return el;
  }

  beforeEach(() => {
    capture.enabled = true;
    capture.record.mockClear();
    ticks = null;
    stops = 0;
    reads = 0;
    facts = [];
    Object.defineProperty(document, "visibilityState", { value: "visible", configurable: true });
  });

  it("records one stall with its page and composer context, and samples until unregistered", async () => {
    const el = spinner();
    const unregister = registerComposerSpinner(el, deps);
    facts = [layerAt(0), layerAt(STEP_DEG), ...Array<CompositeFacts>(6).fill(NO_LAYER), layerAt(30), layerAt(30 + STEP_DEG)];
    await sampleTicks(facts.length);

    expect(capture.record).toHaveBeenCalledTimes(1);
    expect(capture.record.mock.calls[0]).toEqual(["spinner-composite-lost", expect.objectContaining({
      lost_samples: SPINNER_LOST_SAMPLES,
      layer_at_rect: false,
      visibility: "visible",
      focused: document.hasFocus(),
      chrome: "checkpoint,composer-pause-hint",
      recent: "composer-resize@-40",
    })]);

    const readsBefore = reads;
    facts = Array<CompositeFacts>(SPINNER_LOST_SAMPLES).fill(NO_LAYER);
    ticks?.();
    unregister();
    await sampleTicks(SPINNER_LOST_SAMPLES);
    expect(stops).toBe(1);
    expect(reads).toBe(readsBefore + 1);
    expect(capture.record).toHaveBeenCalledTimes(1);
  });

  it("stops at the first unsupported read without recording", async () => {
    registerComposerSpinner(spinner(), deps);
    facts = [{ kind: "unsupported" }];
    await sampleTicks(SPINNER_LOST_SAMPLES + 2);
    expect({ stops, reads, records: capture.record.mock.calls.length }).toEqual({ stops: 1, reads: 1, records: 0 });
  });

  it("stops when the shell cannot be read", async () => {
    registerComposerSpinner(spinner(), { ...deps, read: () => { reads++; return Promise.reject(new Error("closed")); } });
    await sampleTicks(SPINNER_LOST_SAMPLES + 2);
    expect({ stops, reads, records: capture.record.mock.calls.length }).toEqual({ stops: 1, reads: 1, records: 0 });
  });

  it("does not sample while perf capture is off", async () => {
    capture.enabled = false;
    registerComposerSpinner(spinner(), deps);
    await sampleTicks(SPINNER_LOST_SAMPLES + 2);
    expect({ ticking: ticks !== null, reads }).toEqual({ ticking: false, reads: 0 });
  });

  it("samples the shell on its own interval and stops where the window has no composited layers", async () => {
    vi.useFakeTimers();
    const tauri = window as unknown as { __TAURI_INTERNALS__?: object };
    tauri.__TAURI_INTERNALS__ = {};
    shell.invoke.mockReset();
    shell.invoke.mockResolvedValue({ kind: "unsupported" });
    try {
      registerComposerSpinner(spinner());
      await vi.advanceTimersByTimeAsync(SPINNER_SAMPLE_MS * 4);
      expect(shell.invoke.mock.calls).toEqual([["composited_animations"]]);
      expect(capture.record).not.toHaveBeenCalled();
    } finally {
      delete tauri.__TAURI_INTERNALS__;
      vi.useRealTimers();
    }
  });
});
