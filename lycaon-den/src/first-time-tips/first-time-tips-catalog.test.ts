import { parseAppState } from "../platform/persistence/app-state-parse.ts";
import { describe, expect, it } from "vitest";
import {
  FIRST_TIME_TIPS,
  FIRST_TIME_TIP_ROLLOUT, isFirstTimeTipId,
} from "./first-time-tips-catalog.ts";

describe("first-time tips catalog", () => {
  it("derives one globally ordered rollout from unique catalog priorities", () => {
    const priorities = FIRST_TIME_TIP_ROLLOUT.map(
      (id) => FIRST_TIME_TIPS[id].priority,
    );

    expect(new Set(FIRST_TIME_TIP_ROLLOUT).size).toBe(
      Object.keys(FIRST_TIME_TIPS).length,
    );
    expect(new Set(priorities).size).toBe(priorities.length);
    expect(priorities).toEqual([...priorities].sort((left, right) => left - right));
  });

  it("keeps workflow guidance beside the rail instead of over workflow actions", () => {
    expect(FIRST_TIME_TIPS.workflows.preferredPlacement).toBe("right");
  });
});

describe("isFirstTimeTipId own-property membership", () => {
  it("accepts valid persisted tip IDs and rejects unknown and inherited prototype keys", () => {
    const validId = FIRST_TIME_TIP_ROLLOUT[0]!;
    expect(isFirstTimeTipId(validId)).toBe(true);
    expect(isFirstTimeTipId("not-a-real-tip")).toBe(false);
    expect(isFirstTimeTipId("toString")).toBe(false);
    expect(isFirstTimeTipId("constructor")).toBe(false);
    expect(isFirstTimeTipId("valueOf")).toBe(false);
    expect(isFirstTimeTipId("__proto__")).toBe(false);

    const parsed = parseAppState({
      version: 1,
      firstTimeTips: {
        enabled: true,
        dismissed: [validId, "unknown-tip", "toString", "constructor", "valueOf", "__proto__"],
      },
    });
    expect(parsed.firstTimeTips?.dismissed).toEqual([validId]);
  });
});
