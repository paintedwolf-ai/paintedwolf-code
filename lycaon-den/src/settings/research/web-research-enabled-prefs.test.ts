import { describe, expect, it } from "vitest";
import { prefsSnapshot } from "./web-research-enabled-prefs.ts";

describe("web-research-enabled-prefs", () => {
  it("prefsSnapshot sorts provider ids and carries each toggle by itself", () => {
    expect(
      prefsSnapshot(true, false, true, new Set(["direct", "brave"])),
    ).toEqual({
      warming: true,
      guess_domains: false,
      search_enabled: true,
      enabled_providers: ["brave", "direct"],
    });
    expect(prefsSnapshot(false, true, false, new Set(["direct"]))).toEqual({
      warming: false,
      guess_domains: true,
      search_enabled: false,
      enabled_providers: ["direct"],
    });
  });
});
