// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  beginShellLayoutBusy,
  endShellLayoutBusy,
  flushShellLayoutSettleForTests,
  isShellLayoutBusy,
  isShellLayoutUnstable,
  onShellLayoutSettled,
  resetShellLayoutBusyForTests,
  runShellLayoutTransaction,
  sustainShellLayoutBusy,
} from "./shell-layout-busy.ts";

describe("shell-layout-busy", () => {
  afterEach(async () => {
    vi.useRealTimers();
    await flushShellLayoutSettleForTests();
    resetShellLayoutBusyForTests();
    vi.restoreAllMocks();
  });

  it("tracks nested busy spans", async () => {
    expect(isShellLayoutBusy()).toBe(false);
    beginShellLayoutBusy();
    expect(isShellLayoutBusy()).toBe(true);
    beginShellLayoutBusy();
    endShellLayoutBusy();
    expect(isShellLayoutBusy()).toBe(true);
    endShellLayoutBusy();
    expect(isShellLayoutBusy()).toBe(false);
  });

  it("holds asynchronous geometry writes in one span", async () => {
    let finish: (() => void) | undefined;
    const pendingGeometry = new Promise<void>((resolve) => {
      finish = resolve;
    });

    const transaction = runShellLayoutTransaction(async () => {
      expect(isShellLayoutBusy()).toBe(true);
      await pendingGeometry;
      expect(isShellLayoutBusy()).toBe(true);
    });

    expect(isShellLayoutBusy()).toBe(true);
    finish?.();
    await transaction;
    expect(isShellLayoutBusy()).toBe(false);
  });

  it("releases an asynchronous span when its change fails", async () => {
    await expect(
      runShellLayoutTransaction(async () => {
        throw new Error("geometry failed");
      }),
    ).rejects.toThrow("geometry failed");
    expect(isShellLayoutBusy()).toBe(false);
  });

  it("notifies settle listeners only after two real animation frames and cancels if re-entered", () => {
    let nextId = 1;
    const frames = new Map<number, FrameRequestCallback>();
    const raf = vi
      .spyOn(globalThis, "requestAnimationFrame")
      .mockImplementation((cb) => {
        const id = nextId++;
        frames.set(id, cb);
        return id;
      });
    const caf = vi
      .spyOn(globalThis, "cancelAnimationFrame")
      .mockImplementation((id) => {
        frames.delete(id);
      });
    const runNextFrame = () => {
      const [first] = frames.entries();
      expect(first).toBeDefined();
      const [id, cb] = first!;
      frames.delete(id);
      cb(performance.now());
    };

    const listener = vi.fn();
    const stop = onShellLayoutSettled(listener);

    beginShellLayoutBusy();
    endShellLayoutBusy();
    expect(isShellLayoutBusy()).toBe(false);
    expect(isShellLayoutUnstable()).toBe(true);
    expect(listener).not.toHaveBeenCalled();
    expect(frames.size).toBe(1);

    // Frame 1 schedules frame 2 without settling yet.
    runNextFrame();
    expect(isShellLayoutUnstable()).toBe(true);
    expect(listener).not.toHaveBeenCalled();
    expect(frames.size).toBe(1);

    // Frame 2 completes the two-frame settle.
    runNextFrame();
    expect(isShellLayoutUnstable()).toBe(false);
    expect(listener).toHaveBeenCalledTimes(1);
    expect(frames.size).toBe(0);

    // Re-entering busy after frame 1 cancels frame 2 so settle waits for a fresh two-frame span.
    beginShellLayoutBusy();
    endShellLayoutBusy();
    runNextFrame();
    expect(frames.size).toBe(1);
    beginShellLayoutBusy();
    expect(caf).toHaveBeenCalled();
    expect(frames.size).toBe(0);
    expect(listener).toHaveBeenCalledTimes(1);

    endShellLayoutBusy();
    runNextFrame();
    expect(listener).toHaveBeenCalledTimes(1);
    runNextFrame();
    expect(listener).toHaveBeenCalledTimes(2);

    stop();
    beginShellLayoutBusy();
    endShellLayoutBusy();
    runNextFrame();
    runNextFrame();
    expect(listener).toHaveBeenCalledTimes(2);
    expect(raf).toHaveBeenCalled();
  });

  it("stays unstable through settle", async () => {
    beginShellLayoutBusy();
    expect(isShellLayoutUnstable()).toBe(true);
    endShellLayoutBusy();
    expect(isShellLayoutBusy()).toBe(false);
    expect(isShellLayoutUnstable()).toBe(true);

    await flushShellLayoutSettleForTests();
    expect(isShellLayoutUnstable()).toBe(false);
  });

  it("holds one span across a stream of continuous resize events", async () => {
    vi.useFakeTimers();
    const listener = vi.fn();
    const stop = onShellLayoutSettled(listener);

    // Resize quiet marks the end of the span.
    sustainShellLayoutBusy();
    sustainShellLayoutBusy();
    sustainShellLayoutBusy();
    expect(isShellLayoutBusy()).toBe(true);

    await vi.advanceTimersByTimeAsync(100);
    // The quiet window keeps measurements gated.
    expect(isShellLayoutBusy()).toBe(true);

    sustainShellLayoutBusy();
    await vi.advanceTimersByTimeAsync(100);
    expect(isShellLayoutBusy()).toBe(true);

    await vi.advanceTimersByTimeAsync(200);
    expect(isShellLayoutBusy()).toBe(false);
    await flushShellLayoutSettleForTests();
    expect(listener).toHaveBeenCalledTimes(1);

    stop();
    vi.useRealTimers();
  });

  it("nests a bounded drag inside a continuous resize without settling early", async () => {
    vi.useFakeTimers();
    const listener = vi.fn();
    const stop = onShellLayoutSettled(listener);

    sustainShellLayoutBusy();
    beginShellLayoutBusy();
    endShellLayoutBusy();
    // The sustained token still holds the span open.
    expect(isShellLayoutBusy()).toBe(true);
    expect(listener).not.toHaveBeenCalled();

    await vi.advanceTimersByTimeAsync(200);
    expect(isShellLayoutBusy()).toBe(false);
    await flushShellLayoutSettleForTests();
    expect(listener).toHaveBeenCalledTimes(1);

    stop();
    vi.useRealTimers();
  });

  it("clears the busy class when the last span ends", async () => {
    beginShellLayoutBusy();
    expect(
      document.documentElement.classList.contains("den-shell--layout-busy"),
    ).toBe(true);
    endShellLayoutBusy();
    expect(isShellLayoutBusy()).toBe(false);
    expect(
      document.documentElement.classList.contains("den-shell--layout-busy"),
    ).toBe(false);

    await flushShellLayoutSettleForTests();
  });

  it("settles after the quiet window even when wall time rolls backward", async () => {
    vi.useFakeTimers();
    const startWall = Date.parse("2026-12-01T12:00:00Z");
    vi.setSystemTime(startWall);

    sustainShellLayoutBusy();
    expect(isShellLayoutBusy()).toBe(true);

    // Wall clock jumps backward by 60s while monotonic time advances normally.
    vi.setSystemTime(startWall - 60_000);
    await vi.advanceTimersByTimeAsync(120);
    expect(isShellLayoutBusy()).toBe(false);
    await flushShellLayoutSettleForTests();
  });

  it("measures the quiet window by elapsed time independently of wall time", async () => {
    vi.useFakeTimers();
    let elapsed = 1000;
    vi.spyOn(performance, "now").mockImplementation(() => elapsed);
    vi.spyOn(Date, "now").mockReturnValue(Date.parse("2026-12-01T12:00:00Z"));

    sustainShellLayoutBusy();
    expect(isShellLayoutBusy()).toBe(true);

    elapsed += 60;
    await vi.advanceTimersByTimeAsync(60);
    expect(isShellLayoutBusy()).toBe(true);

    // A second resize extends the deadline by 120ms of elapsed time.
    sustainShellLayoutBusy();
    elapsed += 60;
    await vi.advanceTimersByTimeAsync(60);
    expect(isShellLayoutBusy()).toBe(true);

    elapsed += 60;
    await vi.advanceTimersByTimeAsync(60);
    expect(isShellLayoutBusy()).toBe(false);
    await flushShellLayoutSettleForTests();
  });
});
