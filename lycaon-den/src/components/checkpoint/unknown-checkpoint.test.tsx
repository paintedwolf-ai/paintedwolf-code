import { describe, expect, it, vi } from "vitest";
import { render, screen } from "@solidjs/testing-library";
import type { ConsequenceCode } from "../../api/types.ts";
import type { PendingCheckpoint } from "../../chat/checkpoint/checkpoint-model.ts";
import { APPROVALS_COPY } from "../../settings/security/approvals-copy.ts";
import { ApprovalCard } from "./ApprovalCard.tsx";
import { checkpoint, contentCheckpoint, socketCheckpoint } from "./approval-card-test-fixtures.ts";
import { checkpointRowLabel } from "./checkpoint-row-label.ts";

function withKind(kind: string): PendingCheckpoint {
  return { ...checkpoint(), kind: kind as PendingCheckpoint["kind"] };
}

describe("a checkpoint kind this version does not know", () => {
  it("is labelled and carded as unknown while every declared kind keeps its own body", () => {
    const declared = [checkpoint(), contentCheckpoint()];
    for (const known of declared) {
      expect(checkpointRowLabel(known)).not.toBe(APPROVALS_COPY.card.action.unknown);
      const view = render(() => <ApprovalCard projectId="project" checkpoint={known} onToolApproval={vi.fn()} onContentApply={vi.fn()} />);
      expect(view.queryByTestId("unknown-checkpoint-card")).toBeNull();
      view.unmount();
    }
    const unknown = withKind("future_kind");
    expect(checkpointRowLabel(unknown)).toBe(APPROVALS_COPY.card.action.unknown);
    render(() => <ApprovalCard projectId="project" checkpoint={unknown} onToolApproval={vi.fn()} onContentApply={vi.fn()} />);
    expect(screen.getByTestId("unknown-checkpoint-card").textContent).toContain(APPROVALS_COPY.card.unknownKind);
  });

  it("names a high-risk consequence this version does not know as unknown", () => {
    const fixture = socketCheckpoint();
    const tool = fixture.tool_approval;
    if (!tool?.plan.presentation) throw new Error("fixture has no presentation");
    tool.plan.presentation.consequence_code = "future_code" as ConsequenceCode;
    render(() => <ApprovalCard projectId="project" checkpoint={fixture} onToolApproval={vi.fn()} onContentApply={vi.fn()} />);
    expect(screen.getAllByText(APPROVALS_COPY.card.highRisk.consequence.unknown).length).toBeGreaterThan(0);
  });
});
