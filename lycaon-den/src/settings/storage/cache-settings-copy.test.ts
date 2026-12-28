import { describe, expect, it } from "vitest";
import {
  CACHE_SETTINGS_COPY,
  cacheBucketCopy,
  cacheClearAllConfirm,
  cacheClearBucketConfirm,
  cacheClearConfirmTitle,
  cachePresenceLabel,
} from "./cache-settings-copy.ts";

describe("cache-settings-copy", () => {
  it("classifies unknown host ids as non-recoverable without promising rebuild", () => {
    const unk = cacheBucketCopy("future_bucket");
    expect(unk.label).toBe(CACHE_SETTINGS_COPY.unknownBucketLabel);
    expect(unk.hint).toBe("future_bucket");
    expect(unk.recovery).toBe("non_recoverable");

    const confirm = cacheClearBucketConfirm("future_bucket");
    expect(confirm).toContain(CACHE_SETTINGS_COPY.durableKeepNote);
    expect(confirm).not.toMatch(/rebuilt|rebuildable/i);
  });

  it("distinguishes rebuildable buckets from non-recoverable session scratch and debug logs", () => {
    expect(cacheBucketCopy("fetch_cache").recovery).toBe("rebuildable");
    expect(cacheBucketCopy("session_scratch").recovery).toBe("non_recoverable");
    expect(cacheBucketCopy("debug_logs").recovery).toBe("non_recoverable");

    const rebuildableConfirm = cacheClearBucketConfirm("fetch_cache");
    expect(rebuildableConfirm).toContain(CACHE_SETTINGS_COPY.durableKeepNote);
    expect(rebuildableConfirm).toMatch(/rebuilt/i);

    const scratchConfirm = cacheClearBucketConfirm("session_scratch");
    expect(scratchConfirm).toContain(CACHE_SETTINGS_COPY.durableKeepNote);
    expect(scratchConfirm).not.toMatch(/rebuilt|rebuildable/i);
    expect(scratchConfirm).toMatch(/can't be restored/i);
    expect(scratchConfirm).toMatch(/running chats/i);

    const logsConfirm = cacheClearBucketConfirm("debug_logs");
    expect(logsConfirm).not.toMatch(/rebuilt|rebuildable/i);
    expect(logsConfirm).toMatch(/can't be restored/i);
  });

  it("classifies multi-bucket confirmations from bucket ids for all-rebuildable, mixed, and unknown sets", () => {
    const rebuildableIds = ["web_index", "fetch_cache"];
    expect(cacheClearConfirmTitle(rebuildableIds)).toBe(
      CACHE_SETTINGS_COPY.clearAllConfirmTitle,
    );
    const rebuildableAll = cacheClearAllConfirm(rebuildableIds);
    expect(rebuildableAll).toContain("• Web research index");
    expect(rebuildableAll).toContain("• Fetched pages");
    expect(rebuildableAll).toMatch(/Clear all rebuildable/i);
    expect(rebuildableAll).toContain(CACHE_SETTINGS_COPY.durableKeepNote);

    const mixedIds = ["web_index", "session_scratch"];
    expect(cacheClearConfirmTitle(mixedIds)).toBe(
      CACHE_SETTINGS_COPY.clearMixedConfirmTitle,
    );
    const mixedAll = cacheClearAllConfirm(mixedIds);
    expect(mixedAll).toContain("• Web research index");
    expect(mixedAll).toContain("• Session scratch");
    expect(mixedAll).not.toMatch(/Clear all rebuildable/i);
    expect(mixedAll).toMatch(/can't be restored/i);
    expect(mixedAll).toMatch(/running chats/i);

    const unknownIds = ["web_index", "future_bucket"];
    expect(cacheClearConfirmTitle(unknownIds)).toBe(
      CACHE_SETTINGS_COPY.clearMixedConfirmTitle,
    );
    const unknownAll = cacheClearAllConfirm(unknownIds);
    expect(unknownAll).not.toMatch(/Clear all rebuildable/i);
    expect(unknownAll).toMatch(/can't be restored/i);

    expect(cacheClearAllConfirm([])).not.toMatch(/Clear all rebuildable/i);
  });

  it("presence label prefers size when present", () => {
    expect(cachePresenceLabel(false, 2048)).toBe(CACHE_SETTINGS_COPY.empty);
    expect(cachePresenceLabel(true, 2048)).toBe("2.0 KB");
    expect(cachePresenceLabel(true, undefined)).toBe(CACHE_SETTINGS_COPY.present);
  });
});
