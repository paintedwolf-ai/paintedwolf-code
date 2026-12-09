import type { SourceIndexCoverageEvent } from "../../api/types.ts";

const listeners = new Set<(event: SourceIndexCoverageEvent) => void>();

/** Hears each root's file index coverage change; the host publishes no batches. */
export function subscribeSourceIndexCoverage(listener: (event: SourceIndexCoverageEvent) => void): () => void {
  listeners.add(listener);
  return () => { listeners.delete(listener); };
}

export function applySourceIndexCoverageEvent(event: SourceIndexCoverageEvent): void {
  for (const listener of [...listeners]) {
    if (listeners.has(listener)) listener(event);
  }
}
