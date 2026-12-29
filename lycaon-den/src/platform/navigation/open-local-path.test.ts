import { describe, expect, it } from "vitest";
import browserOpenPathCases from "../../../shared/browser-open-path-cases.json";
import { browserCanOpenPath } from "./open-local-path.ts";

describe("browserCanOpenPath", () => {
  it("matches the shared path table", () => {
    for (const [path, expected] of browserOpenPathCases as [string, boolean][]) {
      expect(browserCanOpenPath(path), path).toBe(expected);
    }
  });
});
