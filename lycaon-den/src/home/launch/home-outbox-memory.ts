import { emptyManifest, reachableItemIds, type HomeOutboxManifest } from "./home-launch-model.ts";
import type { HomeOutbox } from "./home-outbox.ts";

/** An outbox that keeps everything in memory; used where no storage exists. */
export function memoryHomeOutbox(initial: HomeOutboxManifest = emptyManifest()): HomeOutbox & {
  blobs: Map<string, Blob>;
  manifest: () => HomeOutboxManifest;
} {
  let manifest = structuredClone(initial);
  const blobs = new Map<string, Blob>();
  return {
    blobs,
    manifest: () => manifest,
    read: async () => structuredClone(manifest),
    commit: async (next, expected) => {
      if (manifest.revision !== expected) return { committed: false, manifest: structuredClone(manifest) };
      manifest = structuredClone({ ...next, format: 1, revision: expected + 1 });
      return { committed: true, manifest: structuredClone(manifest) };
    },
    putBlob: async (itemId, bytes) => { blobs.set(itemId, bytes); },
    readBlob: async (itemId) => blobs.get(itemId),
    sweep: async () => {
      const keep = reachableItemIds(manifest);
      for (const key of [...blobs.keys()]) if (!keep.has(key)) blobs.delete(key);
    },
    fingerprint: async () => undefined,
  };
}
