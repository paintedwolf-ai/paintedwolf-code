import { createSignal, flush } from "solid-js";
import { cleanup, renderHook } from "@solidjs/testing-library";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { createPacedValue } from "./paced-value.ts";
import { createFadingInputHint } from "./fading-input-hint.ts";

beforeEach(() => { vi.useFakeTimers(); });
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

function advance(ms: number) {
  vi.advanceTimersByTime(ms);
  flush();
}

it("coalesces a sustained burst independently per owner and drops pending work on disposal", () => {
  const [source, setSource] = createSignal(0);
  const mount = () => renderHook(() => createPacedValue(source, {
    minIntervalMs: 500, fadeFrom: () => false, fadeOutMs: 120,
  }));
  const first = mount();
  flush();
  for (let i = 1; i <= 5; i++) {
    advance(50);
    flush(() => setSource(i));
  }
  const second = mount();
  flush();
  for (let i = 6; i < 10; i++) {
    advance(50);
    flush(() => setSource(i));
    expect(first.result.value()).toBe(0);
    expect(second.result.value()).toBe(5);
  }
  advance(50);
  expect(first.result.value()).toBe(source());
  expect(second.result.value()).toBe(5);
  second.cleanup();
  advance(800);
  expect(second.result.value()).toBe(5);
  flush(() => setSource(10));
  expect(first.result.value()).toBe(source());
});

it("resets pacing on identity and visibility changes even with motion disabled", () => {
  vi.stubGlobal("matchMedia", () => ({ matches: true }));
  const [source, setSource] = createSignal(0);
  const [key, setKey] = createSignal(1);
  const [visible, setVisible] = createSignal(true);
  const { result } = renderHook(() => createPacedValue(source, {
    identity: key, visible, minIntervalMs: 500, fadeFrom: () => true, fadeOutMs: 120,
  }));
  flush();
  flush(() => setSource(1));
  advance(499);
  expect(result.value()).toBe(0);
  advance(1);
  expect(result.value()).toBe(1);
  expect(result.out()).toBe(false);
  flush(() => setSource(2));
  flush(() => setKey(2));
  expect(result.value()).toBe(source());
  flush(() => setSource(3));
  flush(() => setVisible(false));
  flush(() => setSource(4));
  flush(() => setVisible(true));
  advance(500);
  expect(result.value()).toBe(source());
});

it("restarts hint fades and cancels stale swaps on reversal, clearing and hide", () => {
  const [source, setSource] = createSignal<string | undefined>("a");
  const [visible, setVisible] = createSignal(true);
  const { result } = renderHook(() => createFadingInputHint(source, visible));
  flush();
  const initial = result.text();
  flush(() => setSource("b"));
  advance(90);
  flush(() => setSource("c"));
  advance(119);
  expect(result.text()).toBe(initial);
  expect(result.out()).toBe(true);
  advance(1);
  expect(result.text()).toBe(source());
  const settled = result.text();
  flush(() => setSource(undefined));
  flush(() => setSource(settled));
  expect(result.out()).toBe(false);
  advance(150);
  expect(result.text()).toBe(source());
  flush(() => setSource(undefined));
  flush(() => setVisible(false));
  expect(result.text()).toBeUndefined();
  flush(() => setVisible(true));
  flush(() => setSource(initial));
  advance(150);
  expect(result.text()).toBe(source());
  expect(result.out()).toBe(false);
});
