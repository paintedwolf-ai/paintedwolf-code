import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, expect, it, vi } from "vitest";
import { useNow, type NowResolution } from "./now.ts";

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
