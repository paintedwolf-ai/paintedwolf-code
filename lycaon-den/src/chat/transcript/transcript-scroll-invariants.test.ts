// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  assertWheelObservationSettled,
  forwardScrollReversal,
  observeWheelSettlement,
  type TranscriptScrollSample,
} from "../../../e2e/fixtures/transcript-scroll-invariants.ts";

function sample(overrides: Partial<TranscriptScrollSample>): TranscriptScrollSample {
  return {
    index: 42,
    scrollTop: 5415,
    maxTop: 5415,
    viewportHeight: 720,
    firstVisibleKey: "msg-42",
    firstVisibleTop: -59.71875,
    ...overrides,
  };
}

function createFakeRaf() {
  let nextId = 1;
  const queue = new Map<number, FrameRequestCallback>();
  const raf = vi
    .spyOn(globalThis, "requestAnimationFrame")
    .mockImplementation((cb: FrameRequestCallback) => {
      const id = nextId++;
      queue.set(id, cb);
      return id;
    });
  const caf = vi
    .spyOn(globalThis, "cancelAnimationFrame")
    .mockImplementation((id: number) => {
      queue.delete(id);
    });
  return {
    step() {
      const entries = [...queue.entries()];
      queue.clear();
      for (const [, cb] of entries) {
        cb(0);
      }
      return entries.length;
    },
    pending() {
      return queue.size;
    },
    restore() {
      raf.mockRestore();
      caf.mockRestore();
    },
  };
}

function createScrollerElement() {
  const el = document.createElement("div");
  const row = document.createElement("div");
  row.className = "transcript-viewport-row";
  row.dataset.msgId = "msg-1";
  el.appendChild(row);
  return { el, row };
}

describe("forwardScrollReversal", () => {
  it("allows the observed 1.33px same-row sub-pixel jitter at a growing bottom boundary", () => {
    const trace = [
      sample({ scrollTop: 5415, maxTop: 5415, index: 42, firstVisibleTop: -59.71875 }),
      sample({ scrollTop: 5415, maxTop: 5416, index: 42, firstVisibleTop: -58.390625 }),
    ];
    expect(forwardScrollReversal(trace)).toBeNull();
  });

  it("rejects a 1.5px same-row backscroll away from the bottom boundary", () => {
    const trace = [
      sample({ scrollTop: 2000, maxTop: 5415, index: 20, firstVisibleTop: -60 }),
      sample({ scrollTop: 2000, maxTop: 5416, index: 20, firstVisibleTop: -58.5 }),
    ];
    expect(forwardScrollReversal(trace)).toContain("sample=1");
  });

  it("rejects a 1.5px same-row backscroll at max scroll when maxTop did not grow", () => {
    const trace = [
      sample({ scrollTop: 5415, maxTop: 5415, index: 42, firstVisibleTop: -60 }),
      sample({ scrollTop: 5415, maxTop: 5415, index: 42, firstVisibleTop: -58.5 }),
    ];
    expect(forwardScrollReversal(trace)).toContain("sample=1");
  });

  it("rejects a backward row index even at a growing bottom boundary", () => {
    const trace = [
      sample({ scrollTop: 5415, maxTop: 5415, index: 42, firstVisibleTop: -59.71875 }),
      sample({ scrollTop: 5415, maxTop: 5416, index: 41, firstVisibleTop: -58.390625 }),
    ];
    expect(forwardScrollReversal(trace)).toContain("row=42:msg-42@-59.71875->41:msg-42@-58.390625");
  });
});

describe("observeWheelSettlement", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("waits through stable pre-wheel frames, resets baseline on late delivery, and settles only after 3 post-wheel stable frames", async () => {
    const raf = createFakeRaf();
    const { el } = createScrollerElement();
    const handle = observeWheelSettlement(el);
    let resolved = false;
    void handle.settled.then(() => {
      resolved = true;
    });

    // Fallback starts observation before the wheel event reaches the scroller.
    handle.startFallback();
    for (let i = 0; i < 5; i += 1) {
      raf.step();
    }
    await Promise.resolve();
    expect(resolved).toBe(false);

    // Late wheel event arrives and resets stability baseline.
    el.scrollTop = 400;
    el.dispatchEvent(new Event("wheel"));
    // 1st post-wheel frame sets baseline; 2nd & 3rd reach stable=1,2; 4th reaches stable=3.
    raf.step();
    raf.step();
    raf.step();
    await Promise.resolve();
    expect(resolved).toBe(false);

    raf.step();
    const outcome = await handle.settled;
    expect(outcome).toEqual({
      wheelDelivered: true,
      settled: true,
      frames: 9,
      signature: "400:0:msg-1:0:msg-1:0",
    });
    expect(() => assertWheelObservationSettled(400, outcome)).not.toThrow();
    expect(raf.pending()).toBe(0);
    raf.restore();
  });

  it("exhausts the 60-frame budget without resolving early when no wheel arrives and throws missing-wheel error", async () => {
    const raf = createFakeRaf();
    const { el } = createScrollerElement();
    const handle = observeWheelSettlement(el);
    let resolved = false;
    void handle.settled.then(() => {
      resolved = true;
    });

    handle.startFallback();
    for (let i = 0; i < 59; i += 1) {
      raf.step();
    }
    await Promise.resolve();
    expect(resolved).toBe(false);

    raf.step();
    const outcome = await handle.settled;
    expect(outcome).toEqual({
      wheelDelivered: false,
      settled: false,
      frames: 60,
      signature: "0:0:msg-1:0:msg-1:0",
    });
    expect(() => assertWheelObservationSettled(-400, outcome)).toThrow(
      /wheel input was not delivered/,
    );
    raf.restore();
  });

  it("fails loudly when post-wheel layout oscillates for the full 60-frame budget without settling", async () => {
    const raf = createFakeRaf();
    const { el } = createScrollerElement();
    const handle = observeWheelSettlement(el);
    el.dispatchEvent(new Event("wheel"));

    for (let i = 0; i < 60; i += 1) {
      el.scrollTop = i % 2 === 0 ? 400 : 401;
      raf.step();
    }
    const outcome = await handle.settled;
    expect(outcome).toEqual({
      wheelDelivered: true,
      settled: false,
      frames: 60,
      signature: "401:0:msg-1:0:msg-1:0",
    });
    expect(() => assertWheelObservationSettled(500, outcome)).toThrow(
      /did not settle within 60 frames/,
    );
    raf.restore();
  });
});
