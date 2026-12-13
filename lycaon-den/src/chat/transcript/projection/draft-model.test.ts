import { describe, expect, it } from "vitest";
import type { DraftStatus, MessageKind, MessageRole, MessageVisibility } from "../../../api/types.ts";
import { wireVocabIds } from "../../../test/wire-vocab.ts";
import {
  coordinatorDraftPriorCount,
  isCoordinatorDraftMessage,
  isCoordinatorDraftVariantB,
  isCoordinatorDraftWire,
  isCoordinatorIntermediateStep,
  draftSummaryLine,
} from "./draft-model.ts";

describe("draft-model", () => {
  it("classifies drafts by host-stamped kind only", () => {
    expect(isCoordinatorDraftMessage({ kind: "draft" })).toBe(true);
    expect(isCoordinatorDraftMessage({})).toBe(false);
    expect(isCoordinatorDraftMessage({ kind: "progress_update" })).toBe(false);
  });

  const statuses = [undefined, ...wireVocabIds<DraftStatus>("DraftStatus")];
  const kinds = [undefined, ...wireVocabIds<MessageKind>("MessageKind")];
  const visibilities = [undefined, ...wireVocabIds<MessageVisibility>("MessageVisibility")];
  const toolCalls = [[], [{ id: "tc1", name: "read", args: {} }]];
  const rows = wireVocabIds<MessageRole>("MessageRole").flatMap((role) =>
    statuses.flatMap((draft_status) =>
      kinds.flatMap((kind) =>
        visibilities.flatMap((visibility) =>
          toolCalls.map((tool_calls) => ({ role, draft_status, kind, visibility, tool_calls }))))));

  it("classifies drafts from role, kind and draft status for every wire value", () => {
    for (const row of rows) {
      const open = row.draft_status === undefined || row.draft_status === "live";
      const expected = row.role === "assistant" &&
        (row.draft_status === "live" || (row.kind === "draft" && open));
      expect(isCoordinatorDraftWire(row), JSON.stringify(row)).toBe(expected);
    }
  });

  it("classifies committed draft rows that call tools as intermediate steps", () => {
    for (const row of rows) {
      const expected = row.kind === "draft" && row.draft_status === "committed" &&
        row.tool_calls.length > 0;
      expect(isCoordinatorIntermediateStep(row), JSON.stringify(row)).toBe(expected);
    }
  });

  it("never infers draft-ness from content shape", () => {
    // A closeout-looking envelope without kind=draft is not a draft — the host
    // decides at commit; Den does not sniff prose.
    expect(isCoordinatorDraftMessage({ kind: undefined })).toBe(false);
  });

  it("summarizes draft prose for collapsed rail chrome", () => {
    expect(
      draftSummaryLine(
        "The scan completed and the build baseline was collected.",
      ),
    ).toBe("The scan completed and the build baseline was collected.");
    expect(draftSummaryLine("a".repeat(200)).length).toBe(120);
    expect(draftSummaryLine("line one\nline two")).toBe("line one");
  });

  it("detects draft retries from draft_version_count only", () => {
    expect(isCoordinatorDraftVariantB({ draft_version_count: 1 })).toBe(false);
    expect(isCoordinatorDraftVariantB({ draft_version_count: 2 })).toBe(true);
    expect(coordinatorDraftPriorCount({ draft_version_count: 3 })).toBe(2);
    expect(isCoordinatorDraftVariantB({ draft_version_count: 0 })).toBe(false);
  });
});
