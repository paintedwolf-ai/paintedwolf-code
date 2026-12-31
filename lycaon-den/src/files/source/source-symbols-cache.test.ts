import { beforeEach, describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import type { SourceSymbolsResponse } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { fetchCachedSourceSymbols, resetSourceSymbolsCacheForTests } from "./source-symbols-cache.ts";

const response = (sha256 = "sha"): SourceSymbolsResponse => ({
  sha256, symbols: [{ name: "main", kind: "function", line: 1 }], truncated: false,
});
function fixture() {
  let resolve!: (value: SourceSymbolsResponse) => void;
  const list = vi.fn<LycaonClient["listProjectSourceSymbols"]>(() => new Promise<SourceSymbolsResponse>((done) => { resolve = done; }));
  const client = stubClient({ listProjectSourceSymbols: list });
  const args = { client, projectId: "p", rootId: "r", path: "main.go", sha256: "sha" };
  return { args, list, resolve: (value = response()) => resolve(value) };
}
beforeEach(resetSourceSymbolsCacheForTests);

describe("source symbol revisions", () => {
  it("shares in-flight work and retains immutable results across time", async () => {
    const f = fixture();
    const first = fetchCachedSourceSymbols(f.args);
    const second = fetchCachedSourceSymbols(f.args);
    expect(f.list).toHaveBeenCalledTimes(1);
    f.resolve();
    expect(await first).toBe(await second);
    expect(Object.isFrozen(await first)).toBe(true);
    expect(await fetchCachedSourceSymbols(f.args)).toBe(await first);
    expect(f.list).toHaveBeenCalledTimes(1);
  });

  it("reports a response for a different disk revision as stale without poisoning the cache", async () => {
    const f = fixture();
    const first = fetchCachedSourceSymbols(f.args);
    f.resolve(response("changed"));
    expect(await first).toEqual({ status: "stale" });
    const retry = fetchCachedSourceSymbols(f.args);
    expect(f.list).toHaveBeenCalledTimes(2);
    f.resolve();
    expect(await retry).toEqual({ status: "ready", symbols: response().symbols });
  });

  it("cancels subscribers independently and aborts work when nobody needs it", async () => {
    const f = fixture();
    const a = new AbortController();
    const b = new AbortController();
    const first = fetchCachedSourceSymbols({ ...f.args, signal: a.signal });
    const second = fetchCachedSourceSymbols({ ...f.args, signal: b.signal });
    const firstFailure = expect(first).rejects.toMatchObject({ name: "AbortError" });
    a.abort();
    await firstFailure;
    const sharedSignal = f.list.mock.calls[0]![2]!.signal!;
    expect(sharedSignal.aborted).toBe(false);
    const secondFailure = expect(second).rejects.toMatchObject({ name: "AbortError" });
    b.abort();
    await secondFailure;
    expect(sharedSignal.aborted).toBe(true);
    f.resolve();
  });

  it("isolates connections and evicts old revisions", async () => {
    const list = vi.fn(async (_project: string, path: string) => response(path));
    const client = stubClient({ listProjectSourceSymbols: list });
    const args = { client, projectId: "p", rootId: "r", path: "0", sha256: "0" };
    for (let i = 0; i < 257; i++) await fetchCachedSourceSymbols({ ...args, path: String(i), sha256: String(i) });
    await fetchCachedSourceSymbols(args);
    expect(list).toHaveBeenCalledTimes(258);
    await fetchCachedSourceSymbols({ ...args, client: stubClient({ listProjectSourceSymbols: list }) });
    expect(list).toHaveBeenCalledTimes(259);
  });
});

it("backs off structured analysis failures while allowing a changed revision immediately", async () => {
  vi.useFakeTimers();
  try {
    const { LycaonApiError } = await import("../../api/http.ts");
    const error = new LycaonApiError("Analysis budget exceeded", 503, "source_analysis_incomplete");
    const list = vi.fn().mockRejectedValueOnce(error).mockRejectedValueOnce(error).mockResolvedValueOnce(response("old"));
    const args = { client: stubClient({ listProjectSourceSymbols: list }), projectId: "p", rootId: "r", path: "large.ts", sha256: "old" };
    await expect(fetchCachedSourceSymbols(args)).rejects.toBe(error);
    await expect(fetchCachedSourceSymbols(args)).rejects.toBe(error);
    expect(list).toHaveBeenCalledTimes(1);
    await expect(fetchCachedSourceSymbols({ ...args, sha256: "new" })).rejects.toBe(error);
    expect(list).toHaveBeenCalledTimes(2);
    // Original failure survives the revision change all the way until 1ms before expiry.
    await vi.advanceTimersByTimeAsync(29_999);
    await expect(fetchCachedSourceSymbols(args)).rejects.toBe(error);
    expect(list).toHaveBeenCalledTimes(2);
    // Current failure expires after 30s backoff and retries cleanly.
    await vi.advanceTimersByTimeAsync(2);
    expect(await fetchCachedSourceSymbols(args)).toEqual({ status: "ready", symbols: response("old").symbols });
    expect(list).toHaveBeenCalledTimes(3);
  } finally {
    vi.useRealTimers();
  }
});

it("does not let a late aborted degraded failure hide a newer cached success or drop a pending replacement", async () => {
  const { LycaonApiError } = await import("../../api/http.ts");
  let rejectAborted!: (err: unknown) => void;
  const abortedFlight = new Promise<never>((_, rej) => {
    rejectAborted = rej;
  });
  let resolveReplacement!: (value: SourceSymbolsResponse) => void;
  const replacementFlight = new Promise<SourceSymbolsResponse>((res) => {
    resolveReplacement = res;
  });
  const list = vi.fn()
    .mockReturnValueOnce(abortedFlight)
    .mockReturnValueOnce(replacementFlight);
  const client = stubClient({ listProjectSourceSymbols: list });
  const args = { client, projectId: "p-race", rootId: "r", path: "a.ts", sha256: "sha" };

  const c1 = new AbortController();
  const first = fetchCachedSourceSymbols({ ...args, signal: c1.signal });
  c1.abort();
  await expect(first).rejects.toThrow();

  // Replacement flight is still pending when the aborted flight settles with a degraded failure.
  const second = fetchCachedSourceSymbols(args);
  expect(list).toHaveBeenCalledTimes(2);

  rejectAborted(new LycaonApiError("Analysis budget exceeded", 503, "source_analysis_incomplete"));
  await Promise.resolve();
  await Promise.resolve();

  // A third subscriber shares the still-pending replacement instead of starting a new request.
  const third = fetchCachedSourceSymbols(args);
  expect(list).toHaveBeenCalledTimes(2);

  resolveReplacement(response());
  const [secondResult, thirdResult] = await Promise.all([second, third]);
  expect(secondResult).toEqual({ status: "ready", symbols: response().symbols });
  expect(thirdResult).toBe(secondResult);

  // Cached success remains visible and is not hidden by a 30s failure entry.
  expect(await fetchCachedSourceSymbols(args)).toBe(secondResult);
  expect(list).toHaveBeenCalledTimes(2);
});

describe("outside file symbols", () => {
  it("skips requests for an outside root without a fileId", async () => {
    const list = vi.fn(async () => response());
    const client = stubClient({ listProjectSourceSymbols: list });
    const result = await fetchCachedSourceSymbols({
      client, projectId: "p-out", rootId: "outside-root", isOutside: true, path: "tmp/a.yml", sha256: "sha",
    });
    expect(result).toEqual({ status: "ready", symbols: [] });
    expect(list).not.toHaveBeenCalled();
  });

  it("forwards fileId and isolates cache entries by fileId for outside roots", async () => {
    const list = vi.fn<LycaonClient["listProjectSourceSymbols"]>(async () => response());
    const client = stubClient({ listProjectSourceSymbols: list });
    const first = await fetchCachedSourceSymbols({
      client, projectId: "p-out-2", rootId: "outside-root-2", isOutside: true, fileId: "file-1", path: "tmp/a.go", sha256: "sha",
    });
    expect(first).toEqual({ status: "ready", symbols: response().symbols });
    expect(list).toHaveBeenCalledTimes(1);
    expect(list.mock.calls[0]![2]).toMatchObject({ fileId: "file-1", rootId: "outside-root-2" });
    await fetchCachedSourceSymbols({
      client, projectId: "p-out-2", rootId: "outside-root-2", isOutside: true, fileId: "file-2", path: "tmp/a.go", sha256: "sha",
    });
    expect(list).toHaveBeenCalledTimes(2);
  });
});
