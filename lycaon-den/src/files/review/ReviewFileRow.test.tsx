import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import type { ReviewListRow } from "./review-model.ts";
import { ReviewFileRow } from "./ReviewFileRow.tsx";
import { TEST_OWNER_PERSON_ID } from "../../platform/connection/host-identity-test.ts";

function listRow(overrides: Partial<ReviewListRow> = {}): ReviewListRow {
  return {
    fileId: "file-gone",
    rootId: "r1",
    path: "src/gone.ts",
    basename: "gone.ts",
    dirname: "src",
    op: "delete",
    lastTs: "2026-08-14T12:00:00Z",
    attribution: "",
    steps: [],
    tip: { state: "absent" },
    unpresentedAgentEffects: 0,
    presentationEffectId: null,
    presentationOrdinal: null,
    contributors: [{ kind: "agent", sessionId: "", personId: "", label: "" }],
    liveVerb: null,
    livePhase: null,
    sandbox: false,
    added: null,
    removed: 12,
    ...overrides,
    headMatch: overrides.headMatch ?? "unknown",
  };
}

describe("ReviewFileRow revert", () => {
  it("renders contributors in detail without chat buttons", () => {
    const onOpen = vi.fn();
    render(() => <ReviewFileRow row={listRow({ contributors: [
      { kind: "agent", sessionId: "chat-a", personId: "", label: "Fix auth" },
      { kind: "agent", sessionId: "chat-b", personId: "", label: "Add tests" },
      { kind: "user", sessionId: "chat-a", personId: TEST_OWNER_PERSON_ID, label: "" },
    ] })} reserveStat={false} expanded stepsOpen={false} onOpen={onOpen}
      onToggleSteps={() => {}} onOpenStep={() => {}} onRowMenu={() => {}} />);
    expect(screen.getByText("Fix auth")).toBeTruthy();
    expect(screen.getByText("Add tests")).toBeTruthy();
  });

  it("keeps Revert visible on a tombstone", () => {
    const onRevert = vi.fn();
    render(() => (
      <ReviewFileRow
        row={listRow()}
        reserveStat={false}
        expanded={false}
        stepsOpen={false}
        onOpen={() => {}}
        onRevert={onRevert}
        onToggleSteps={() => {}}
        onOpenStep={() => {}}
        onRowMenu={() => {}}
      />
    ));
    const button = screen.getByTestId("changes-row-revert");
    expect(button.className).toContain("den-review-revert--ready");
    expect(button.getAttribute("aria-label")).toBe("Restore gone.ts to comparison baseline");
    expect(button.querySelector(".den-theme-icon")).not.toBeNull();
    expect(button.textContent).toBe("");
    fireEvent.click(button);
    expect(onRevert).toHaveBeenCalledTimes(1);
  });

  it("renders rename operation metadata as Renamed for both row detail and step history", () => {
    const renameStep = {
      id: "eff-rename",
      project_id: "p1",
      operation_id: "op-rename",
      file_id: "file-moved",
      before_version_id: "v0",
      after_version_id: "v1",
      workspace_kind: "project" as const,
      root_id: "r1",
      path: "src/moved.ts",
      entry_kind: "file" as const,
      op: "rename" as const,
      origin: "agent" as const,
      session_id: "chat-a",
      turn: 2,
      ordinal: 5,
      tool_call_id: "call-1",
      tool_name: "rename_file",
      cause: "tool",
      capture_quality: "exact" as const,
      observed_at: "2026-08-14T12:00:00Z",
      contributors: [],
    };
    const writeStep = {
      ...renameStep,
      id: "step-write-1",
      operation_id: "op-write-1",
      after_version_id: "ver-write-1",
      op: "write" as const,
      ordinal: 4,
      tool_name: "write_file",
    };
    render(() => (
      <ReviewFileRow
        row={listRow({
          fileId: "file-moved",
          path: "src/moved.ts",
          basename: "moved.ts",
          op: "rename",
          tip: { state: "content", sha256: "abc" },
          steps: [writeStep, renameStep],
        })}
        reserveStat={false}
        expanded
        stepsOpen
        onOpen={() => {}}
        onToggleSteps={() => {}}
        onOpenStep={() => {}}
        onRowMenu={() => {}}
      />
    ));
    expect(screen.getByTestId("changes-row-detail").textContent).toContain("Renamed");
    expect(screen.queryByText(/^Created/)).toBeNull();
    const stepText = screen.getAllByTestId("changes-step").map((el) => el.textContent ?? "").join("\n");
    expect(stepText).toContain("Renamed");
    expect(stepText).not.toContain("Modified · rename_file");
  });
});
