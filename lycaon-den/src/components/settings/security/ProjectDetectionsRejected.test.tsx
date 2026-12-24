/** @vitest-environment happy-dom */
import { stubClient } from "../../../test/client-fixture.ts";
import { describe, expect, it, vi } from "vitest";
import { render, screen, waitFor } from "@solidjs/testing-library";
import { DETECTION_PACK_REJECT_CODE } from "../../../api/vocab.generated.ts";
import { DETECTIONS_COPY } from "../../../settings/security/approvals-settings-copy.ts";
import { createSettingsStore, INITIAL_SETTINGS_STATE } from "../../../store/settings-store.ts";
import { ApprovalsPanel } from "./ApprovalsPanel.tsx";

const CODES = Object.values(DETECTION_PACK_REJECT_CODE);

function renderProject(listDetectionPacks: ReturnType<typeof vi.fn>) {
  const client = stubClient({ listDetectionPacks, listApprovalGrants: vi.fn().mockResolvedValue({ grants: [] }) });
  render(() => (
    <ApprovalsPanel
      client={client}
      settingsStore={createSettingsStore(INITIAL_SETTINGS_STATE)}
      alwaysProjectScope
      initialTab="ask"
      projectId="proj-1"
    />
  ));
}

describe("a project's detection packs", () => {
  it.each(CODES)("names an entry refused as %s on the project's approvals page", async (code) => {
    const listDetectionPacks = vi.fn().mockResolvedValue({
      packs: [],
      rejected: { "": { id: "", code, detail: "the fault in the file" } },
    });
    renderProject(listDetectionPacks);

    const row = await waitFor(() => screen.getByTestId("detection-rejected-row-0"));
    expect(listDetectionPacks).toHaveBeenCalledWith("proj-1");
    expect(row.getAttribute("data-code")).toBe(code);
    expect(row.textContent).toContain(DETECTIONS_COPY.rejectedReason(code));
    expect(row.textContent).toContain("the fault in the file");
  });

  it("says when the packs could not be loaded and stays quiet when all applied", async () => {
    renderProject(vi.fn().mockRejectedValue(new Error("offline")));
    await waitFor(() => screen.getByTestId("detection-rejected-load-error"));
    document.body.replaceChildren();

    const listDetectionPacks = vi.fn().mockResolvedValue({ packs: [], rejected: {} });
    renderProject(listDetectionPacks);
    await waitFor(() => expect(listDetectionPacks).toHaveBeenCalled());
    expect(screen.queryByTestId("detection-rejected")).toBeNull();
    expect(screen.queryByTestId("detection-rejected-load-error")).toBeNull();
  });
});
