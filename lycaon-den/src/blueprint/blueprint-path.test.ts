import { describe, expect, it } from "vitest";
import blueprintPathCases from "../../shared/blueprint-path-cases.json";
import { boundBlueprintRelPath } from "./blueprint-path.ts";
import { overlayRel } from "../platform/files/overlay-dir.ts";

describe("boundBlueprintRelPath", () => {
  it("returns bound convention paths", () => {
    const bound = overlayRel("blueprints", "weather.md");
    expect(boundBlueprintRelPath(bound)).toBe(bound);
  });

  it("returns empty when unbound", () => {
    expect(boundBlueprintRelPath("")).toBe("");
    expect(boundBlueprintRelPath(null)).toBe("");
    expect(boundBlueprintRelPath("plans/weather.md")).toBe("");
  });

  it("matches the shared blueprint convention path table", () => {
    for (const [rawPath, wantValid] of blueprintPathCases as [string, boolean][]) {
      const normalized = rawPath.trim();
      expect(boundBlueprintRelPath(rawPath), `path=${JSON.stringify(rawPath)}`).toBe(
        wantValid ? normalized : "",
      );
    }
  });
});
