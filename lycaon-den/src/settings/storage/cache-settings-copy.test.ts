import { describe, expect, it } from "vitest";
import {
  CACHE_SETTINGS_COPY,
  cacheBucketCopy,
  cacheClearAllConfirm,
  cacheClearBucketConfirm,
  cacheClearConfirmTitle,
  cacheClearDecision,
  cachePresenceLabel,
} from "./cache-settings-copy.ts";

describe("cache-settings-copy", () => {
  it("classifies unknown host ids as non-recoverable with structured decision fields", () => {
    const unk = cacheBucketCopy("future_bucket");
    expect(unk.label).toBe(CACHE_SETTINGS_COPY.unknownBucketLabel);
    expect(unk.hint).toBe("future_bucket");
    expect(unk.recovery).toBe("non_recoverable");

    const decision = cacheClearDecision(["future_bucket"]);
    expect(decision.recovery).toBe("non_recoverable");
    expect(decision.title).toBe(CACHE_SETTINGS_COPY.clearBucketTitle);
    expect(decision.bucketIds).toEqual(["future_bucket"]);
    expect(decision.permanentBucketIds).toEqual(["future_bucket"]);
    expect(decision.rebuildableBucketIds).toEqual([]);
    expect(decision.message).toContain(CACHE_SETTINGS_COPY.durableKeepNote);
    expect(cacheClearBucketConfirm("future_bucket")).toBe(decision.message);
  });

  it("distinguishes rebuildable buckets from non-recoverable session scratch and debug logs", () => {
    expect(cacheBucketCopy("fetch_cache").recovery).toBe("rebuildable");
    expect(cacheBucketCopy("session_scratch").recovery).toBe("non_recoverable");
    expect(cacheBucketCopy("debug_logs").recovery).toBe("non_recoverable");

    const rebuildable = cacheClearDecision(["fetch_cache"]);
    expect(rebuildable.recovery).toBe("rebuildable");
    expect(rebuildable.permanentBucketIds).toEqual([]);
    expect(rebuildable.rebuildableBucketIds).toEqual(["fetch_cache"]);
    expect(rebuildable.message).toContain(CACHE_SETTINGS_COPY.durableKeepNote);

    const scratch = cacheClearDecision(["session_scratch"]);
    expect(scratch.recovery).toBe("non_recoverable");
    expect(scratch.permanentBucketIds).toEqual(["session_scratch"]);
    expect(scratch.rebuildableBucketIds).toEqual([]);
    expect(scratch.message).toContain(CACHE_SETTINGS_COPY.durableKeepNote);
    expect(scratch.message).not.toBe(rebuildable.message);

    const logs = cacheClearDecision(["debug_logs"]);
    expect(logs.recovery).toBe("non_recoverable");
    expect(logs.permanentBucketIds).toEqual(["debug_logs"]);
    expect(logs.rebuildableBucketIds).toEqual([]);
  });

  it("classifies multi-bucket decisions for all-rebuildable, mixed (including debug logs), and unknown sets", () => {
    const rebuildable = cacheClearDecision(["web_index", "fetch_cache"]);
    expect(rebuildable.recovery).toBe("rebuildable");
    expect(rebuildable.title).toBe(CACHE_SETTINGS_COPY.clearAllConfirmTitle);
    expect(rebuildable.permanentBucketIds).toEqual([]);
    expect(rebuildable.rebuildableBucketIds).toEqual(["web_index", "fetch_cache"]);
    expect(rebuildable.message).toContain(cacheBucketCopy("web_index").label);
    expect(rebuildable.message).toContain(cacheBucketCopy("fetch_cache").label);
    expect(cacheClearConfirmTitle(["web_index", "fetch_cache"])).toBe(rebuildable.title);
    expect(cacheClearAllConfirm(["web_index", "fetch_cache"])).toBe(rebuildable.message);

    const mixedWithLogs = cacheClearDecision(["web_index", "session_scratch", "debug_logs"]);
    expect(mixedWithLogs.recovery).toBe("mixed");
    expect(mixedWithLogs.title).toBe(CACHE_SETTINGS_COPY.clearMixedConfirmTitle);
    expect(mixedWithLogs.permanentBucketIds).toEqual(["session_scratch", "debug_logs"]);
    expect(mixedWithLogs.rebuildableBucketIds).toEqual(["web_index"]);
    expect(mixedWithLogs.message).toContain(cacheBucketCopy("session_scratch").label);
    expect(mixedWithLogs.message).toContain(cacheBucketCopy("debug_logs").label);

    const unknownMixed = cacheClearDecision(["web_index", "future_bucket"]);
    expect(unknownMixed.recovery).toBe("mixed");
    expect(unknownMixed.title).toBe(CACHE_SETTINGS_COPY.clearMixedConfirmTitle);
    expect(unknownMixed.permanentBucketIds).toEqual(["future_bucket"]);
    expect(unknownMixed.rebuildableBucketIds).toEqual(["web_index"]);

    const empty = cacheClearDecision([]);
    expect(empty.recovery).toBe("non_recoverable");
    expect(empty.bucketIds).toEqual([]);
  });

  it("presence label prefers size when present", () => {
    expect(cachePresenceLabel(false, 2048)).toBe(CACHE_SETTINGS_COPY.empty);
    expect(cachePresenceLabel(true, 2048)).toBe("2.0 KB");
    expect(cachePresenceLabel(true, undefined)).toBe(CACHE_SETTINGS_COPY.present);
  });
});
