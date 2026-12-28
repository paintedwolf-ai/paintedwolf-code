// @vitest-environment jsdom
import { describe, expect, it, vi } from "vitest";
import type { Message } from "../../api/types.ts";
import { flushScrollportFrameForTests } from "../../platform/scrolling/scrollport-frame.ts";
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
});

describe("watchWorkerTranscriptLoadMore", () => {
  const makePair = () => {
    const vp = document.createElement("div");
    const activity = document.createElement("div");
    vp.getBoundingClientRect = () =>
      ({ top: 0, bottom: 400, left: 0, right: 400, width: 400, height: 400, x: 0, y: 0, toJSON: () => ({}) }) as DOMRect;
    // activity.top = -10 keeps the "older" edge within lookahead on every check.
    activity.getBoundingClientRect = () =>
      ({ top: -10, bottom: 300, left: 0, right: 400, width: 400, height: 310, x: 0, y: -10, toJSON: () => ({}) }) as DOMRect;
    return { vp, activity };
  };

  const flushMicrotasks = async () => {
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
  };

  it("bounds rejecting loads on an unchanged viewport edge and resumes on scroll or cursor change", async () => {
    const { vp, activity } = makePair();
    let resident = installTailWindow(emptyTranscriptWindow(), page(rows(50, 60), true, false), { resetPages: true });
    let shouldReject = true;
    const load = vi.fn(async () => {
      if (shouldReject) throw new Error("transient-network");
      return true;
    });
    const onLoading = vi.fn();

    const watcher = watchWorkerTranscriptLoadMore({
      viewport: vp,
      activity: () => activity,
      resident: () => resident,
      load,
      onLoading,
    });

    watcher.check();
    await flushMicrotasks();
    // Drive multiple controlled scrollport frames with no scroll or cursor change: must stay bounded at 1 call.
    for (let i = 0; i < 5; i += 1) {
      flushScrollportFrameForTests(vp);
      await flushMicrotasks();
    }
    expect(load).toHaveBeenCalledTimes(1);
    expect(onLoading).toHaveBeenLastCalledWith(undefined);

    // Resumed scroll activity clears the stall and retries once.
    shouldReject = false;
    vp.dispatchEvent(new Event("scroll"));
    flushScrollportFrameForTests(vp);
    await flushMicrotasks();
    expect(load).toHaveBeenCalledTimes(2);

    // Updating the resident cursor also allows a new bounded request.
    resident = installTailWindow(emptyTranscriptWindow(), page(rows(40, 50), true, false), { resetPages: true });
    flushScrollportFrameForTests(vp);
    await flushMicrotasks();
    expect(load).toHaveBeenCalledTimes(3);

    watcher.stop();
  });

  it("ignores settlement and schedules no further frames after disposal while in flight", async () => {
    const { vp, activity } = makePair();
    const resident = installTailWindow(emptyTranscriptWindow(), page(rows(50, 60), true, false), { resetPages: true });
    let rejectLoad!: (reason?: unknown) => void;
    const load = vi.fn(
      () =>
        new Promise<boolean>((_resolve, reject) => {
          rejectLoad = reject;
        }),
    );
    const onLoading = vi.fn();

    const watcher = watchWorkerTranscriptLoadMore({
      viewport: vp,
      activity: () => activity,
      resident: () => resident,
      load,
      onLoading,
    });

    watcher.check();
    expect(load).toHaveBeenCalledTimes(1);
    expect(onLoading).toHaveBeenCalledWith("older");

    watcher.stop();
    onLoading.mockClear();
    rejectLoad(new Error("aborted-after-stop"));
    await flushMicrotasks();
    flushScrollportFrameForTests(vp);
    await flushMicrotasks();

    expect(onLoading).not.toHaveBeenCalled();
    expect(load).toHaveBeenCalledTimes(1);
  });
});
