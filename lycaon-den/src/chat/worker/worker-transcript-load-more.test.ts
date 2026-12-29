// @vitest-environment jsdom
import { describe, expect, it, vi } from "vitest";
import type { Message } from "../../api/types.ts";
import {
  applyTranscriptPage,
  emptyTranscriptWindow,
  installTailWindow,
  transcriptPageRequest,
  type TranscriptWindow,
} from "../transcript/layout/transcript-window.ts";
import {
  watchWorkerTranscriptLoadMore,
  workerTranscriptEdgeInReach,
} from "./worker-transcript-load-more.ts";

function rows(from: number, to: number): Message[] {
  return Array.from({ length: to - from + 1 }, (_, i) => ({
    id: `m${from + i}`, ord: from + i, seq: from + i, content: "", created_at: "t",
    role: "assistant", origin: "model", authority: "none", trust_tier: "trusted",
  }));
}

function page(messages: Message[], before: boolean, after: boolean) {
  return { messages, hasMoreBefore: before, hasMoreAfter: after };
}

const viewport = { top: 100, bottom: 900 };

describe("worker transcript edge in reach", () => {
  const withHistory = installTailWindow(emptyTranscriptWindow(), page(rows(901, 1000), true, false), { resetPages: true });
  const withGap: TranscriptWindow = applyTranscriptPage(
    withHistory,
    transcriptPageRequest(withHistory, "start")!,
    page(rows(1, 100), false, true),
  )!;

  it("reads from the first row when the reader meets the activity from above", () => {
    expect(workerTranscriptEdgeInReach(withHistory, { top: 400, bottom: 5000 }, viewport, { fromAbove: true })).toBe("start");
  });

  it("extends older history only for a reader inside the activity", () => {
    expect(workerTranscriptEdgeInReach(withHistory, { top: 400, bottom: 5000 }, viewport, { fromAbove: false })).toBeUndefined();
    expect(workerTranscriptEdgeInReach(withHistory, { top: -1000, bottom: 5000 }, viewport, { fromAbove: false })).toBe("older");
    // Beyond two viewports of lookahead the reader is not near the edge yet.
    expect(workerTranscriptEdgeInReach(withHistory, { top: -1600, bottom: 5000 }, viewport, { fromAbove: false })).toBeUndefined();
  });

  it("reads toward the tail when the end of contiguous history comes into reach", () => {
    expect(workerTranscriptEdgeInReach(withGap, { top: -4000, bottom: 2000 }, viewport, { fromAbove: false })).toBe("newer");
    expect(workerTranscriptEdgeInReach(withGap, { top: -4000, bottom: 3000 }, viewport, { fromAbove: false })).toBeUndefined();
    // A reader below the activity is not reading toward its end.
    expect(workerTranscriptEdgeInReach(withGap, { top: -4000, bottom: 50 }, viewport, { fromAbove: false })).toBeUndefined();
  });

  it("asks for nothing once the whole transcript is resident", () => {
    const whole = installTailWindow(emptyTranscriptWindow(), page(rows(1, 100), false, false), { resetPages: true });
    expect(workerTranscriptEdgeInReach(whole, { top: 400, bottom: 900 }, viewport, { fromAbove: true })).toBeUndefined();
  });

  it("pauses after a failed page load at an unchanged edge and retries after scroll motion", async () => {
    const frames: FrameRequestCallback[] = [];
    const raf = vi.spyOn(globalThis, "requestAnimationFrame").mockImplementation((cb) => {
      frames.push(cb);
      return frames.length;
    });
    const caf = vi.spyOn(globalThis, "cancelAnimationFrame").mockImplementation(() => {});
    const drainMicrotasks = async () => {
      for (let i = 0; i < 8; i++) await Promise.resolve();
    };
    const flushFrames = async (limit = 5) => {
      await drainMicrotasks();
      for (let i = 0; i < limit && frames.length > 0; i++) {
        const batch = frames.splice(0, frames.length);
        for (const cb of batch) cb(performance.now());
        await drainMicrotasks();
      }
    };

    const vp = document.createElement("div");
    vp.getBoundingClientRect = () => ({ top: 100, bottom: 900, left: 0, right: 400, width: 400, height: 800, x: 0, y: 100, toJSON: () => ({}) });
    const act = document.createElement("div");
    act.getBoundingClientRect = () => ({ top: -200, bottom: 5000, left: 0, right: 400, width: 400, height: 5200, x: 0, y: -200, toJSON: () => ({}) });

    let shouldFail = true;
    const whole = installTailWindow(emptyTranscriptWindow(), page(rows(1, 100), false, false), { resetPages: true });
    let currentResident = withHistory;
    const load = vi.fn(async () => {
      if (shouldFail) throw new Error("network error");
      currentResident = whole;
      return true;
    });
    const loadingStates: Array<string | undefined> = [];

    const watcher = watchWorkerTranscriptLoadMore({
      viewport: vp,
      activity: () => act,
      resident: () => currentResident,
      load,
      onLoading: (edge) => loadingStates.push(edge),
    });

    try {
      watcher.check();
      await Promise.resolve();
      await Promise.resolve();
      await flushFrames(5);

      // Must not hot-loop on subsequent frames while the edge is unchanged.
      expect(load).toHaveBeenCalledTimes(1);
      expect(loadingStates[loadingStates.length - 1]).toBeUndefined();

      // Explicit scroll motion clears the failure hold and allows a retry.
      shouldFail = false;
      vp.scrollTop = 25;
      vp.dispatchEvent(new Event("scroll"));
      await flushFrames(2);
      expect(load).toHaveBeenCalledTimes(2);

      // After stop, further scroll events do not trigger loads.
      watcher.stop();
      vp.scrollTop = 50;
      vp.dispatchEvent(new Event("scroll"));
      await flushFrames(2);
      expect(load).toHaveBeenCalledTimes(2);
    } finally {
      watcher.stop();
      raf.mockRestore();
      caf.mockRestore();
    }
  });
});
