import { afterEach, expect, it, vi } from "vitest";
import type { SearchResponse } from "../api/types.ts";
import { createSearchRefresh, searchWarming } from "./search-refresh.ts";

afterEach(() => vi.useRealTimers());

it("continues slow indexing at bounded frequency and stops on completion", () => {
  vi.useFakeTimers();
  const refresh = createSearchRefresh();
  const result = { issues: [{ reason: "catalog_warming" }] } as SearchResponse;
  const rerun = vi.fn(() => refresh.schedule(result, rerun));
  refresh.schedule(result, rerun);
  vi.advanceTimersByTime(120_000);
  expect(rerun.mock.calls.length).toBeGreaterThan(20);
  expect(rerun.mock.calls.length).toBeLessThan(30);
  refresh.schedule({ issues: [] } as unknown as SearchResponse, rerun);
  vi.advanceTimersByTime(30_000);
  expect(vi.getTimerCount()).toBe(0);
});

it("cancels content-index retries when the query or visible surface changes", () => {
  vi.useFakeTimers();
  const refresh = createSearchRefresh();
  const rerun = vi.fn();
  const result = { issues: [{ reason: "index_warming" }] } as SearchResponse;
  refresh.schedule(result, rerun);
  refresh.clear();
  vi.advanceTimersByTime(30_000);
  expect(rerun).not.toHaveBeenCalled();
  refresh.reset();
  refresh.schedule(result, rerun);
  vi.advanceTimersByTime(750);
  expect(rerun).toHaveBeenCalledTimes(1);
});

it("keeps refreshing while a readable generation is incomplete or updating", () => {
  const filling = { issues: [{ reason: "catalog_incomplete" }] } as SearchResponse;
  const nothing = { issues: [{ reason: "catalog_warming" }] } as SearchResponse;
  expect(searchWarming(filling)).toBe(true);
  expect(searchWarming(nothing)).toBe(true);
  expect(searchWarming({ issues: [{ executor: "code", reason: "catalog_refreshing" }] })).toBe(true);
});

it("schedules a retry for a partial generation so late hits arrive on their own", () => {
  vi.useFakeTimers();
  const refresh = createSearchRefresh();
  const rerun = vi.fn();
  refresh.schedule({ issues: [{ reason: "catalog_incomplete" }] } as SearchResponse, rerun);
  vi.advanceTimersByTime(750);
  expect(rerun).toHaveBeenCalledTimes(1);
});

it("advances pending symbol discovery and stops at terminal coverage gaps", () => {
  vi.useFakeTimers();
  const refresh = createSearchRefresh();
  const rerun = vi.fn();
  refresh.schedule({ issues: [{ executor: "symbol", reason: "symbol_pending" }] }, rerun);
  vi.advanceTimersByTime(750);
  expect(rerun).toHaveBeenCalledTimes(1);
  for (const reason of ["catalog_bounded", "files_skipped", "symbol_budget", "result_limit"] as const) {
    refresh.schedule({ issues: [{ executor: "symbol", reason }] }, rerun);
    expect(vi.getTimerCount()).toBe(0);
  }
  refresh.schedule({ issues: [{ executor: "code", reason: "time_budget" }] }, rerun);
  expect(vi.getTimerCount()).toBe(0);
});

it("bounds pending symbol refreshes and permits a new explicit search", () => {
  vi.useFakeTimers();
  const refresh = createSearchRefresh();
  const result = { issues: [{ reason: "symbol_pending" }] } as SearchResponse;
  const rerun = vi.fn(() => refresh.schedule(result, rerun));
  refresh.schedule(result, rerun);
  expect(refresh.symbolExhausted()).toBe(false);
  vi.advanceTimersByTime(300_000);
  expect(rerun).toHaveBeenCalledTimes(20);
  expect(refresh.symbolExhausted()).toBe(true);
  expect(vi.getTimerCount()).toBe(0);
  refresh.reset();
  expect(refresh.symbolExhausted()).toBe(false);
  refresh.schedule(result, rerun);
  vi.advanceTimersByTime(750);
  expect(rerun).toHaveBeenCalledTimes(21);
  refresh.clear();
});

it("retains the symbol retry allowance across catalog warming responses", () => {
  vi.useFakeTimers();
  const refresh = createSearchRefresh();
  const pending = { issues: [{ reason: "symbol_pending" }] } as SearchResponse;
  const warming = { issues: [{ reason: "catalog_warming" }] } as SearchResponse;
  let symbols = 0;
  const symbolRetry = vi.fn(() => {
    symbols++;
    refresh.schedule(warming, warmingRetry);
  });
  const warmingRetry = vi.fn(() => refresh.schedule(pending, symbolRetry));
  refresh.schedule(pending, symbolRetry);
  vi.advanceTimersByTime(300_000);
  expect(symbols).toBe(20);
  expect(warmingRetry).toHaveBeenCalledTimes(20);
  expect(vi.getTimerCount()).toBe(0);
  refresh.reset();
  refresh.schedule(pending, symbolRetry);
  vi.advanceTimersByTime(750);
  expect(symbols).toBe(21);
  refresh.clear();
});
