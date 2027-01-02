import { describe, expect, it } from "vitest";
import { queryScanScoped } from "./search-export.ts";

describe("search-export", () => {
  it("detects scan-scoped queries", () => {
    expect(queryScanScoped("kind:scan severity")).toBe(true);
    expect(queryScanScoped("shape:artifact token")).toBe(true);
    expect(queryScanScoped("needle")).toBe(false);
    expect(queryScanScoped("kind:web fetch")).toBe(false);
    expect(queryScanScoped("   ")).toBe(false);
  });

  it("rejects negated scan scopes and quoted literal filter text", () => {
    expect(queryScanScoped("NOT kind:scan severity")).toBe(false);
    expect(queryScanScoped("-kind:scan severity")).toBe(false);
    expect(queryScanScoped("NOT shape:artifact token")).toBe(false);
    expect(queryScanScoped('"kind:scan" severity')).toBe(false);
    expect(queryScanScoped('"shape:artifact" token')).toBe(false);
  });

  it("rejects competing positive kinds in either order while allowing negated competing kinds", () => {
    expect(queryScanScoped("kind:scan kind:code")).toBe(false);
    expect(queryScanScoped("kind:code kind:scan")).toBe(false);
    expect(queryScanScoped("shape:artifact kind:code")).toBe(false);
    expect(queryScanScoped("kind:code shape:artifact")).toBe(false);

    expect(queryScanScoped("kind:scan NOT kind:code")).toBe(true);
    expect(queryScanScoped("NOT kind:code kind:scan")).toBe(true);
    expect(queryScanScoped("kind:scan -kind:web")).toBe(true);
    expect(queryScanScoped("-kind:web kind:scan")).toBe(true);
  });
});
