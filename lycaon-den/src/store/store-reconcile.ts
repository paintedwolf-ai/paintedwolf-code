import { $PROXY, reconcile, snapshot } from "solid-js";
import {
  invalidateTranscriptWindowCache,
  type TranscriptWindow,
} from "../chat/transcript/layout/transcript-window.ts";

function isStoreProxy(value: unknown): boolean {
  return value !== null && typeof value === "object" && Boolean((value as Record<PropertyKey, unknown>)[$PROXY]);
}

function ownShallowCopy<T>(value: T): T {
  if (value === null || value === undefined || typeof value !== "object") return value;
  if (Array.isArray(value)) return value.slice() as unknown as T;
  if (Object.getPrototypeOf(value) === Object.prototype) return { ...(value as object) } as T;
  return value;
}

function plainValue<T>(value: T): T {
  if (value === null || value === undefined || typeof value !== "object") return value;
  // Unwrap store and `currentView` proxies (including nested ones) so `reconcile` never adopts a proxy into itself.
  return snapshot(value);
}

/**
 * Reconciles an object or array field on a Solid store draft in place via
 * Solid's own `reconcile`, falling back to an owned shallow copy when the slot
 * is absent, not a store proxy, or represents a different keyed entity.
 */
export function reconcileStoreSlot<T extends object, K extends keyof T>(
  target: T,
  key: K,
  next: T[K],
  idKey: string | null = null,
): void {
  const incoming = plainValue(next);
  const current = target[key];
  if (
    !isStoreProxy(current) ||
    incoming === null ||
    incoming === undefined ||
    typeof incoming !== "object" ||
    Array.isArray(current) !== Array.isArray(incoming)
  ) {
    // Shallow-copy plain containers so Solid's store never claims caller-owned objects.
    target[key] = ownShallowCopy(incoming);
    return;
  }
  if (idKey !== null && !Array.isArray(current)) {
    const curId = (current as Record<string, unknown>)[idKey];
    const nextId = (incoming as Record<string, unknown>)[idKey];
    if (curId !== undefined && curId !== nextId) {
      target[key] = ownShallowCopy(incoming);
      return;
    }
  }
  reconcile(incoming as never, idKey)(current as never);
}

/**
 * Reconciles a `TranscriptWindow` draft in place via Solid's `reconcile` and
 * advances `revision` so readers subscribing to `transcript.revision` (and
 * window derivation caches) invalidate without replacing the container object.
 */
export function reconcileTranscriptWindow(
  target: TranscriptWindow,
  next: TranscriptWindow,
  preserveRevision = false,
): void {
  if (target === next) return;
  const plainNext = plainValue(next);
  const incoming = preserveRevision
    ? plainNext
    : { ...plainNext, revision: Math.max(target.revision ?? 0, plainNext.revision ?? 0) + 1 };
  if (!isStoreProxy(target)) {
    Object.assign(target, incoming);
    if (preserveRevision && plainNext.revision === undefined) delete target.revision;
    invalidateTranscriptWindowCache(target);
    return;
  }
  reconcile(incoming, "id")(target);
  invalidateTranscriptWindowCache(target);
}
