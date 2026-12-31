import { describe, expect, it } from "vitest";
import { cn } from "./cn.ts";
import { BUTTON_MERGE_CLASSES } from "./tw-merge.ts";

describe("cn", () => {
  it("joins truthy parts with spaces", () => {
    expect(cn("a", "b", "c")).toBe("a b c");
  });

  it("skips falsy parts", () => {
    expect(cn("a", false, null, undefined, "b")).toBe("a b");
  });

  it("returns empty string when all parts are falsy", () => {
    expect(cn(false, null, undefined)).toBe("");
  });

  it("conflict-merges Tailwind spacing utilities so the last wins", () => {
    expect(cn("px-8 py-2", "px-4")).toBe("py-2 px-4");
  });

  it("conflict-merges btn-* variant utilities so the last wins", () => {
    expect(cn("btn-primary", "btn-ghost")).toBe("btn-ghost");
  });

  it("lets caller padding override primitive defaults without duplicate px-*", () => {
    expect(cn("btn-primary px-8", "px-4")).toBe("btn-primary px-4");
  });

  it("conflict-merges btn-primary-compact and btn-no as base variants in both orders while preserving orthogonal modifiers", () => {
    expect(cn("btn-primary-compact", "btn-ghost")).toBe("btn-ghost");
    expect(cn("btn-ghost", "btn-primary-compact")).toBe("btn-primary-compact");
    expect(cn("btn-no", "btn-secondary")).toBe("btn-secondary");
    expect(cn("btn-secondary", "btn-no")).toBe("btn-no");
    expect(cn("btn-ghost btn-compact", "btn-secondary")).toBe("btn-compact btn-secondary");
    expect(cn("btn-no btn-no--armed", "btn-danger")).toBe("btn-no--armed btn-danger");
  });

  it("merges input skins in both orders while keeping wrapper layout utilities orthogonal", () => {
    expect(cn("den-input", "den-rules-input")).toBe("den-rules-input");
    expect(cn("den-rules-input", "den-input")).toBe("den-input");
    expect(cn("den-input", "den-select")).toBe("den-select");
    expect(cn("den-select", "den-input")).toBe("den-input");
    expect(cn("den-select", "den-rules-input")).toBe("den-rules-input");
    expect(cn("den-rules-input", "den-select")).toBe("den-select");
    expect(cn("den-select w-full", "max-w-xs")).toBe("den-select w-full max-w-xs");
    expect(cn("btn-link", "btn-icon")).toBe("btn-icon");
    expect(cn("btn-icon", "btn-link")).toBe("btn-link");
  });

  it("conflict-merges every declared button class in BUTTON_MERGE_CLASSES in both orders", () => {
    expect(BUTTON_MERGE_CLASSES.length).toBeGreaterThanOrEqual(8);
    for (let i = 0; i < BUTTON_MERGE_CLASSES.length; i++) {
      for (let j = i + 1; j < BUTTON_MERGE_CLASSES.length; j++) {
        const a = BUTTON_MERGE_CLASSES[i]!;
        const b = BUTTON_MERGE_CLASSES[j]!;
        expect(cn(a, b)).toBe(b);
        expect(cn(b, a)).toBe(a);
      }
    }
  });
});
