import { describe, expect, it } from "vitest";
import {
  DEVICE_TO_MIRROR_SECTION,
  MIRROR_TO_DEVICE_SECTION,
  isProjectSettingsMirrorSection,
} from "./project-settings-overlay-copy.ts";

describe("project settings overlay sections", () => {
  it("maps mirror sections to device Settings counterparts", () => {
    const sections = Object.keys(MIRROR_TO_DEVICE_SECTION) as Array<keyof typeof MIRROR_TO_DEVICE_SECTION>;
    expect(sections).toEqual(["providers", "approvals", "mcp", "scanners"]);
    for (const section of sections) {
      const counterpart = MIRROR_TO_DEVICE_SECTION[section];
      expect(DEVICE_TO_MIRROR_SECTION[counterpart]).toBe(section);
      expect(isProjectSettingsMirrorSection(section)).toBe(true);
    }
    expect(isProjectSettingsMirrorSection("tests")).toBe(false);
    expect(isProjectSettingsMirrorSection("constructor")).toBe(false);
  });
});
