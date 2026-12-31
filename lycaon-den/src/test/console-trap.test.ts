import { describe, expect, it } from "vitest";
import { isAllowlistedConsoleNoise } from "./console-trap.ts";

describe("console-trap allowlist", () => {
  it("allowlists only direct reactivity-store warning prefixes, never arbitrary payloads", () => {
    expect(isAllowlistedConsoleNoise(["[reactivity-store] traversal depth"])).toBe(true);
    expect(isAllowlistedConsoleNoise(["Unhandled error", "[reactivity-store]"])).toBe(false);
    expect(isAllowlistedConsoleNoise(["Failed to parse [reactivity-store] payload"])).toBe(false);
    expect(isAllowlistedConsoleNoise([new Error("[reactivity-store] boom")])).toBe(false);
  });
});
