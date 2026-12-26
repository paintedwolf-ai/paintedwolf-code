import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { createReconnectBackoff } from "./reconnect-backoff.ts";

beforeEach(() => { vi.useFakeTimers(); });
afterEach(() => { vi.useRealTimers(); });

it("waits longer after each failure, up to a minute, and starts over once the stream delivers", () => {
  const backoff = createReconnectBackoff();
  const delays = Array.from({ length: 10 }, () => backoff.fail());
  expect(delays).toEqual([...delays].sort((a, b) => a - b));
  expect(delays[1]).toBeGreaterThan(delays[0]!);
  expect(delays.at(-1)).toBe(60_000);
  backoff.reset();
  expect(backoff.attempts()).toBe(0);
  expect(backoff.fail()).toBe(delays[0]);
});

it("ends a wait early, leaves no timer behind and forgets the failures", async () => {
  const backoff = createReconnectBackoff();
  const waiting = backoff.wait(backoff.fail());
  backoff.wake();
  await waiting;
  expect(vi.getTimerCount()).toBe(0);
  expect(backoff.attempts()).toBe(0);
});
