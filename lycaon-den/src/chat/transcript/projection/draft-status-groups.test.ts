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
        isCoordinatorDraftWire({ role: "assistant", kind: "draft", draft_status: status, visibility: "internal" }),
      ).toBe(isDraftStatusOpen(status));
    }
  });

  it("treats only settled drafts as committed orchestration steps", () => {
    for (const status of declared) {
      expect(
        isCoordinatorIntermediateStep({
          kind: "draft",
          draft_status: status,
          tool_calls: [{ id: "call", name: "read", args: {} }],
        }),
      ).toBe(isDraftStatusSettled(status));
    }
  });

  it("refuses a status this build does not declare", () => {
    expect(
      isCoordinatorDraftWire({ role: "assistant", kind: "draft", draft_status: unknownStatus, visibility: "internal" }),
    ).toBe(false);
    expect(
      isCoordinatorIntermediateStep({
        kind: "draft",
        draft_status: unknownStatus,
        tool_calls: [{ id: "call", name: "read", args: {} }],
      }),
    ).toBe(false);
  });
});
