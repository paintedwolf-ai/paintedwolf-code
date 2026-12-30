import type { LycaonClient } from "../../api/client.ts";
import type { SourceSymbol } from "../../api/types.ts";
import { LycaonApiError } from "../../api/http.ts";
import { isApiErrorCodeSourceAnalysisDegraded } from "../../api/vocab-groups.generated.ts";

const MAX_ENTRIES = 256;
const MAX_BYTES = 4 * 1024 * 1024;
type Symbols = readonly SourceSymbol[];
type ReadySymbolsResult = { readonly status: "ready"; readonly symbols: Symbols };
export type CachedSourceSymbolsResult =
  | ReadySymbolsResult
  | { readonly status: "stale" };
type Entry = { result: ReadySymbolsResult; bytes: number };
type Flight = { controller: AbortController; result: Promise<CachedSourceSymbolsResult>; users: number };
type Cache = { entries: Map<string, Entry>; flights: Map<string, Flight>; failures: Map<string, { error: LycaonApiError; until: number }>; bytes: number };
let caches = new WeakMap<LycaonClient, Cache>();

function cacheFor(client: LycaonClient): Cache {
  let cache = caches.get(client);
  if (!cache) {
    cache = { entries: new Map(), flights: new Map(), failures: new Map(), bytes: 0 };
    caches.set(client, cache);
  }
  return cache;
}

function retain(cache: Cache, key: string, result: ReadySymbolsResult): void {
  const bytes = key.length * 2 + result.symbols.reduce((sum, s) => sum + 32 + 2 * (s.name.length + s.kind.length), 0);
  if (bytes > MAX_BYTES / 4) return;
  cache.entries.set(key, { result, bytes });
  cache.bytes += bytes;
  while (cache.entries.size > MAX_ENTRIES || cache.bytes > MAX_BYTES) {
    const oldest = cache.entries.entries().next().value;
    if (!oldest) break;
    cache.entries.delete(oldest[0]);
    cache.bytes -= oldest[1].bytes;
  }
}

/** A consumer cancels its subscription; only the last departure cancels shared work. */
function subscribe(flight: Flight, signal?: AbortSignal): Promise<CachedSourceSymbolsResult> {
  flight.users++;
  return new Promise((resolve, reject) => {
    let settled = false;
    const finish = (complete: () => void) => {
      if (settled) return;
      settled = true;
      signal?.removeEventListener("abort", abort);
      flight.users--;
      complete();
    };
    const abort = () => {
      finish(() => reject(new DOMException("Source symbol request aborted", "AbortError")));
      // Reactive replacement can subscribe to the same revision in this turn.
      queueMicrotask(() => {
        if (flight.users === 0) flight.controller.abort();
      });
    };
    signal?.addEventListener("abort", abort, { once: true });
    flight.result.then(
      (symbols) => finish(() => resolve(symbols)),
      (error: unknown) => finish(() => reject(error instanceof Error
        ? error : new Error(typeof error === "string" ? error : "Source symbol request failed"))),
    );
    if (signal?.aborted) abort();
  });
}

/** Bounded content-addressed outlines, isolated by backend connection and scope. */
export async function fetchCachedSourceSymbols(args: {
  client: LycaonClient;
  projectId: string;
  rootId: string;
  isOutside?: boolean;
  fileId?: string;
  path: string;
  sha256: string | null;
  sessionId?: string;
  worktreeId?: string | readonly string[];
  signal?: AbortSignal;
}): Promise<CachedSourceSymbolsResult> {
  args.signal?.throwIfAborted();
  const sha = args.sha256?.trim() ?? "";
  if (!sha) return { status: "ready", symbols: [] };
  if (args.isOutside && !args.fileId) return { status: "ready", symbols: [] };
  const wtKey = Array.isArray(args.worktreeId) ? args.worktreeId.join(",") : (args.worktreeId ?? "");
  const key = [args.projectId, args.sessionId?.trim() ?? "", wtKey, args.rootId, args.fileId ?? "", args.path, sha].join("\0");
  const cache = cacheFor(args.client);
  const failure = cache.failures.get(key);
  if (failure && failure.until > Date.now()) throw failure.error;
  cache.failures.delete(key);
  const hit = cache.entries.get(key);
  if (hit) {
    cache.entries.delete(key);
    cache.entries.set(key, hit);
    return hit.result;
  }
  let flight = cache.flights.get(key);
  if (!flight || flight.controller.signal.aborted) {
    const controller = new AbortController();
    const next: Flight = {
      controller,
      users: 0,
      result: Promise.resolve({ status: "ready", symbols: [] }),
    };
    next.result = args.client.listProjectSourceSymbols(args.projectId, args.path, {
      ...(args.fileId ? { fileId: args.fileId } : {}), rootId: args.rootId, sessionId: args.sessionId, ...(args.worktreeId ? { worktreeId: args.worktreeId } : {}), signal: controller.signal,
    }).then((response): CachedSourceSymbolsResult => {
      controller.signal.throwIfAborted();
      // A file may change between the buffer read and the outline request.
      if (response.sha256 !== sha) return { status: "stale" };
      const symbols = Object.freeze(response.symbols.map((symbol) => Object.freeze({ ...symbol })));
      const result: ReadySymbolsResult = Object.freeze({ status: "ready", symbols });
      retain(cache, key, result);
      return result;
    }).catch((error: unknown) => {
      if (
        !controller.signal.aborted &&
        cache.flights.get(key) === next &&
        error instanceof LycaonApiError &&
        isApiErrorCodeSourceAnalysisDegraded(error.code)
      ) {
        cache.failures.set(key, { error, until: Date.now() + 30_000 });
        while (cache.failures.size > 64) {
          const oldest = cache.failures.keys().next().value;
          if (oldest === undefined) break;
          cache.failures.delete(oldest);
        }
      }
      throw error;
    }).finally(() => {
      if (cache.flights.get(key) === next) cache.flights.delete(key);
    });
    cache.flights.set(key, next);
    flight = next;
  }
  return subscribe(flight, args.signal);
}

export function resetSourceSymbolsCacheForTests(): void {
  caches = new WeakMap();
}
