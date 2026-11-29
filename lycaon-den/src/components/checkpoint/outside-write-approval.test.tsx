import { render } from "@solidjs/testing-library";
import { expect, it, vi } from "vitest";
import { ApprovalCard } from "./ApprovalCard.tsx";
import { outsideWriteCheckpoint } from "./approval-card-test-fixtures.ts";

it("shows temporary and ordinary outside folders on the same approval", () => {
  const locations = ["/private/tmp", "/opt/build-output"];
  const view = render(() => (
    <ApprovalCard
      projectId="project"
      checkpoint={outsideWriteCheckpoint(locations)}
      onToolApproval={vi.fn()}
      onContentApply={vi.fn()}
    />
  ));

  for (const path of locations) {
    expect(view.container.textContent).toContain(path);
  }
});
