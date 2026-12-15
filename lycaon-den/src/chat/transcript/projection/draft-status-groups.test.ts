import { describe, expect, it } from "vitest";
import type { DraftStatus } from "../../../api/types.ts";
import {
  DRAFT_STATUS_GROUPS,
  isDraftStatusOpen,
  isDraftStatusSettled,
} from "../../../api/vocab-groups.generated.ts";
import { isCoordinatorDraftWire, isCoordinatorIntermediateStep } from "./draft-model.ts";

const declared = Object.keys(DRAFT_STATUS_GROUPS) as DraftStatus[];
const unknownStatus = "undeclared" as DraftStatus;

describe("draft status groups", () => {
  it("treats only open drafts as streaming coordinator slots", () => {
    for (const status of declared) {
      expect(
        isCoordinatorDraftWire({ role: "assistant", kind: "draft", draft_status: status }),
      ).toBe(isDraftStatusOpen(status));
    }
  });

  it("treats only step drafts as committed orchestration steps", () => {
    for (const status of declared) {
      expect(
        isCoordinatorIntermediateStep({
          draft_status: status,
        }),
      ).toBe(status === "step");
    }
    expect(isDraftStatusSettled("committed")).toBe(true);
    expect(isDraftStatusSettled("step")).toBe(true);
  });

  it("refuses a status this build does not declare", () => {
    expect(
      isCoordinatorDraftWire({ role: "assistant", kind: "draft", draft_status: unknownStatus }),
    ).toBe(false);
    expect(
      isCoordinatorIntermediateStep({
        draft_status: unknownStatus,
      }),
    ).toBe(false);
  });
});
