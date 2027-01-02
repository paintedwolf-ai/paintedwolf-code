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
      const label = cacheBucketCopy(id).label;
      const rebuildable = cacheClearBucketConfirm({ id, rebuildable: true });
      expect(rebuildable).toContain(`Clear “${label}”?`);
      expect(rebuildable).toContain(CACHE_SETTINGS_COPY.durableKeepNote);
      expect(rebuildable).toContain("This can be rebuilt later.");
      expect(rebuildable).not.toContain("This can’t be rebuilt.");

      const permanent = cacheClearBucketConfirm({ id, rebuildable: false });
      expect(permanent).toContain(`Clear “${label}”?`);
      expect(permanent).toContain(CACHE_SETTINGS_COPY.durableKeepNote);
      expect(permanent).toContain("This can’t be rebuilt.");
      expect(permanent).not.toContain("This can be rebuilt later.");

      const missing = cacheClearBucketConfirm({ id, rebuildable: undefined as unknown as boolean });
      expect(missing).toContain(`Clear “${label}”?`);
      expect(missing).toContain("This can’t be rebuilt.");
      expect(missing).not.toContain("This can be rebuilt later.");
    }
    const fetchLabel = `• ${cacheBucketCopy("fetch_cache").label}`;
    const scratchLabel = `• ${cacheBucketCopy("session_scratch").label}`;
    const logsLabel = `• ${cacheBucketCopy("debug_logs").label}`;

    const normal = cacheClearAllConfirm([
      { id: "fetch_cache", rebuildable: true },
      { id: "session_scratch", rebuildable: false },
    ]);
    expect(normal).toBe(
      [
        `${CACHE_SETTINGS_COPY.clearAllLabel}?`,
        `Can be rebuilt later:\n${fetchLabel}`,
        `Can’t be rebuilt:\n${scratchLabel}`,
        CACHE_SETTINGS_COPY.durableKeepNote,
      ].join("\n\n"),
    );

    const flipped = cacheClearAllConfirm([
      { id: "fetch_cache", rebuildable: false },
      { id: "session_scratch", rebuildable: true },
    ]);
    expect(flipped).toBe(
      [
        `${CACHE_SETTINGS_COPY.clearAllLabel}?`,
        `Can be rebuilt later:\n${scratchLabel}`,
        `Can’t be rebuilt:\n${fetchLabel}`,
        CACHE_SETTINGS_COPY.durableKeepNote,
      ].join("\n\n"),
    );

    const missingRebuildable = cacheClearAllConfirm([
      { id: "fetch_cache", rebuildable: true },
      { id: "debug_logs", rebuildable: undefined as unknown as boolean },
    ]);
    expect(missingRebuildable).toBe(
      [
        `${CACHE_SETTINGS_COPY.clearAllLabel}?`,
        `Can be rebuilt later:\n${fetchLabel}`,
        `Can’t be rebuilt:\n${logsLabel}`,
        CACHE_SETTINGS_COPY.durableKeepNote,
      ].join("\n\n"),
    );

    const onlyRebuildable = cacheClearAllConfirm([{ id: "fetch_cache", rebuildable: true }]);
    expect(onlyRebuildable).toContain(`Can be rebuilt later:\n${fetchLabel}`);
    expect(onlyRebuildable).not.toContain("Can’t be rebuilt:");

    const onlyPermanent = cacheClearAllConfirm([{ id: "session_scratch", rebuildable: false }]);
    expect(onlyPermanent).toContain(`Can’t be rebuilt:\n${scratchLabel}`);
    expect(onlyPermanent).not.toContain("Can be rebuilt later:");
  });

  it("presence label prefers size when present", () => {
    expect(cachePresenceLabel(false, 2048)).toBe(CACHE_SETTINGS_COPY.empty);
    expect(cachePresenceLabel(true, 2048)).toBe("2.0 KB");
    expect(cachePresenceLabel(true, undefined)).toBe(CACHE_SETTINGS_COPY.present);
  });
});
