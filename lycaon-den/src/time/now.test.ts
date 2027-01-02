// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, expect, it, vi } from "vitest";
import { useNow, type NowResolution } from "./now.ts";
import { formatRelativeTime } from "./time-copy.ts";

const disposeAll: Array<() => void> = [];

afterEach(() => {
  while (disposeAll.length) disposeAll.pop()?.();
  flush();
  vi.useRealTimers();
});

function observeClock(resolution: NowResolution, enabled?: () => boolean): () => number {
  const read = createRoot((dispose) => {
    disposeAll.push(dispose);
    return useNow(resolution, enabled);
  });
  flush();
  return read;
}

it("keeps the minute clock steady while a shared second clock is running", () => {
  vi.useFakeTimers();
  const start = Date.parse("2026-12-01T12:00:30Z");
  vi.setSystemTime(start);
  const minute = observeClock("minute");
  const second = observeClock("second");
  expect(vi.getTimerCount()).toBe(1);

  vi.advanceTimersByTime(1000);
  flush();
  expect(second()).toBe(start + 1000);
  expect(minute()).toBe(start);
  vi.advanceTimersByTime(29_000);
  flush();
  expect(minute()).toBe(start + 30_000);
});

it("changes cadence as callers become inactive and releases its only timer", () => {
  vi.useFakeTimers();
  vi.setSystemTime(Date.parse("2026-12-01T12:00:30Z"));
  const [active, setActive] = createSignal(true);
  const minute = observeClock("minute", active);
  const second = observeClock("second", active);
  expect(vi.getTimerCount()).toBe(1);
  disposeAll.pop()!();
  flush();
  const minuteAtSwitch = minute();
  const secondAtSwitch = second();

  vi.advanceTimersByTime(1000);
  flush();
  expect(minute()).toBe(minuteAtSwitch);
  expect(second()).toBe(secondAtSwitch);
  vi.advanceTimersByTime(29_050);
  flush();
  expect(minute()).toBe(minuteAtSwitch + 30_050);

  setActive(false);
  flush();
  expect(vi.getTimerCount()).toBe(0);
  setActive(true);
  flush();
  expect(vi.getTimerCount()).toBe(1);
});

function setVisibility(state: DocumentVisibilityState): void {
  Object.defineProperty(document, "visibilityState", {
    configurable: true,
    value: state,
  });
  document.dispatchEvent(new Event("visibilitychange"));
  flush();
}

it("resamples on visible restore after wall-clock jumps and crosses 60s, 60m, and 48h age boundaries", () => {
  vi.useFakeTimers();
  const origin = Date.parse("2026-12-01T12:00:00Z");
  vi.setSystemTime(origin + 59_000);
  const minute = observeClock("minute");
  expect(formatRelativeTime(origin, minute())).toBe("just now");

  // Hidden jump does not publish until document becomes visible.
  vi.setSystemTime(origin + 60_000);
  setVisibility("hidden");
  expect(formatRelativeTime(origin, minute())).toBe("just now");

  setVisibility("visible");
  expect(formatRelativeTime(origin, minute())).toBe("1m ago");

  // 59m -> 60m (1h) boundary on visible restore.
  vi.setSystemTime(origin + 59 * 60_000);
  setVisibility("visible");
  expect(formatRelativeTime(origin, minute())).toBe("59m ago");

  vi.setSystemTime(origin + 60 * 60_000);
  setVisibility("visible");
  expect(formatRelativeTime(origin, minute())).toBe("1h ago");

  // 47h -> 48h (2d) boundary on visible restore.
  vi.setSystemTime(origin + 47 * 3600_000);
  setVisibility("visible");
  expect(formatRelativeTime(origin, minute())).toBe("47h ago");

  vi.setSystemTime(origin + 48 * 3600_000);
  setVisibility("visible");
  expect(formatRelativeTime(origin, minute())).toBe("2d ago");

  // Backward wall-clock jump to a different floor minute also resamples on visible restore.
  vi.setSystemTime(origin + 30_000);
  setVisibility("visible");
  expect(formatRelativeTime(origin, minute())).toBe("just now");
});

it("handles visibility jumps with a shared elapsed subscriber and preserves mixed subscription teardown", () => {
  vi.useFakeTimers();
  const start = Date.parse("2026-12-01T12:00:05Z");
  vi.setSystemTime(start);
  const minute = observeClock("minute");
  const second = observeClock("second");
  expect(vi.getTimerCount()).toBe(1);

  // Wall jump across a minute boundary while hidden then visible updates both clocks.
  const nextMinute = Date.parse("2026-12-01T12:02:10Z");
  vi.setSystemTime(nextMinute);
  setVisibility("hidden");
  expect(minute()).toBe(start);
  setVisibility("visible");
  expect(second()).toBe(nextMinute);
  expect(minute()).toBe(nextMinute);

  // Same-minute wall jump updates second immediately and minute at the next minute boundary.
  const sameMinute = Date.parse("2026-12-01T12:02:45Z");
  vi.setSystemTime(sameMinute);
  setVisibility("visible");
  expect(second()).toBe(sameMinute);
  vi.advanceTimersByTime(15_000);
  flush();
  expect(minute()).toBe(sameMinute + 15_000);

  // Disposing the second subscriber leaves the minute subscriber active; disposing the last releases timer and listener.
  disposeAll.pop()!();
  flush();
  expect(vi.getTimerCount()).toBe(1);
  const later = Date.parse("2026-12-01T12:05:00Z");
  vi.setSystemTime(later);
  setVisibility("visible");
  expect(minute()).toBe(later);

  disposeAll.pop()!();
  flush();
  expect(vi.getTimerCount()).toBe(0);
  const afterDispose = Date.parse("2026-12-01T12:10:00Z");
  vi.setSystemTime(afterDispose);
  setVisibility("visible");
  expect(minute()).toBe(later);
});

it("re-arms the minute timer on visible restore so ticks align to the minute boundary", () => {
  vi.useFakeTimers();
  const start = Date.parse("2026-12-01T12:00:10Z");
  vi.setSystemTime(start);
  const minute = observeClock("minute");
  expect(minute()).toBe(start);

  // Jump wall time while hidden to :45 of a later minute; old timer still has 50_050ms left.
  const restored = Date.parse("2026-12-01T12:02:45Z");
  vi.setSystemTime(restored);
  setVisibility("hidden");
  setVisibility("visible");
  expect(minute()).toBe(restored);

  // Re-armed timer must fire 15_050ms later at 12:03:00.050Z rather than 50_050ms later.
  vi.advanceTimersByTime(15_050);
  flush();
  expect(minute()).toBe(restored + 15_050);
});

it("does not publish an extra minute tick in the same minute when transitioning from second to minute cadence", () => {
  vi.useFakeTimers();
  const start = Date.parse("2026-12-01T12:00:10Z");
  vi.setSystemTime(start);
  const minute = observeClock("minute");
  const second = observeClock("second");

  vi.advanceTimersByTime(15_000);
  flush();
  expect(second()).toBe(start + 15_000);
  expect(minute()).toBe(start);

  // Drop the second subscriber inside the same minute (12:00:25Z).
  disposeAll.pop()!();
  flush();
  expect(minute()).toBe(start);

  // Next publication happens at the next minute boundary (12:01:00.050Z).
  vi.advanceTimersByTime(35_050);
  flush();
  expect(minute()).toBe(start + 50_050);
});
