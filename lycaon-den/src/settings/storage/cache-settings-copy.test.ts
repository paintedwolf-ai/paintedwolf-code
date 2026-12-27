import { describe, expect, it } from "vitest";
import {
  CACHE_SETTINGS_COPY,
  cacheBucketCopy,
  cacheClearAllConfirm,
  cacheClearBucketConfirm,
  cachePresenceLabel,
} from "./cache-settings-copy.ts";

describe("cache-settings-copy", () => {
  it("uses generic label for unknown host ids", () => {
    const unk = cacheBucketCopy("future_bucket");
    expect(unk.label).toBe(CACHE_SETTINGS_COPY.unknownBucketLabel);
    expect(unk.hint).toBe("future_bucket");
  });

  it("builds confirms that keep durable messaging", () => {
    expect(cacheClearBucketConfirm({ id: "fetch_cache", rebuildable: true })).toContain(
      CACHE_SETTINGS_COPY.durableKeepNote,
    );
  });

  it("reads what a clear loses from the host, never from the group", () => {
    for (const id of ["fetch_cache", "session_scratch"] as const) {
      expect(cacheClearBucketConfirm({ id, rebuildable: true })).not.toBe(cacheClearBucketConfirm({ id, rebuildable: false }));
    }
    const listed = (rebuildable: boolean) => cacheClearAllConfirm([
      { id: "fetch_cache", rebuildable }, { id: "session_scratch", rebuildable: !rebuildable },
    ]);
    const label = cacheBucketCopy("fetch_cache").label;
    expect(listed(true).indexOf(label)).toBeLessThan(listed(false).indexOf(label));
  });

  it("presence label prefers size when present", () => {
    expect(cachePresenceLabel(false, 2048)).toBe(CACHE_SETTINGS_COPY.empty);
    expect(cachePresenceLabel(true, 2048)).toBe("2.0 KB");
    expect(cachePresenceLabel(true, undefined)).toBe(CACHE_SETTINGS_COPY.present);
  });
});
