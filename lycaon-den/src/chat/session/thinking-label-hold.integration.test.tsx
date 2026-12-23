import { createSignal, flush } from "solid-js";
import { cleanup, renderHook } from "@solidjs/testing-library";
import { afterEach, expect, it, vi } from "vitest";
import { createThinkingLabelHold } from "./thinking-label-hold.ts";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

it("samples lazily on fixed ticks and follows measured progress until live mode ends", () => {
  vi.useFakeTimers();
  const [source, setSource] = createSignal("a");
  const [visible, setVisible] = createSignal(false);
  const [immediate, setImmediate] = createSignal(false);
  const resolveLabel = vi.fn(() => source());
  const { result: displayed } = renderHook(() =>
    createThinkingLabelHold({ visible, immediate, resolveLabel }));
  flush();
  expect(resolveLabel).not.toHaveBeenCalled();
  flush(() => setVisible(true));
  expect(displayed()).toBe(source());
  resolveLabel.mockClear();
  vi.advanceTimersByTime(4000);
  flush(() => setSource("b"));
  expect(resolveLabel).not.toHaveBeenCalled();
  vi.advanceTimersByTime(1000);
  flush();
  expect(displayed()).toBe(source());
  vi.advanceTimersByTime(2000);
  flush(() => setImmediate(true));
  for (const count of [8, 120]) {
    flush(() => setSource(String(count)));
    expect(displayed()).toBe(source());
  }
  flush(() => { setImmediate(false); setSource("c"); });
  const onExit = source();
  flush(() => setSource("d"));
  expect(displayed()).toBe(onExit);
  vi.advanceTimersByTime(3000);
  flush();
  expect(displayed()).toBe(source());
  flush(() => setVisible(false));
  resolveLabel.mockClear();
  vi.advanceTimersByTime(6000);
  expect(displayed()).toBeUndefined();
  expect(resolveLabel).not.toHaveBeenCalled();
});
