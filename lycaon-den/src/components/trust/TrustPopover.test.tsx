import { fireEvent, render, screen } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import type { ProjectTrust, TrustSurfaceId } from "../../api/types.ts";
import { TrustPopoverBody } from "./TrustPopover.tsx";
import { trustDotState } from "../../settings/security/trust-model.ts";

function trust(): ProjectTrust {
  const ids: TrustSurfaceId[] = ["agents_md", "skills", "project_settings", "project_mcp", "scan_config", "prompt_overrides", "extension_config", "extension_suggestions"];
  return { project_id: "project", unread_count: 8,
    review: { id: "review", project_id: "project", changes: ids.map(id => ({ id, root_id: "root", root_label: "Root", path: `${id}.yaml`, surface_ids: [id], kind: "added", before: "", after: "content" })) },
    surfaces: ids.map(id => ({ id, label: id, count: 1, items: [], group: "steering", applying: true, device_enabled: true, project_enabled: true, seen: id !== "extension_suggestions" })) };
}

describe("trust popup", () => {
  it("bounds its rows and opens the same complete review from every category", () => {
    const onOpen = vi.fn();
    render(() => <TrustPopoverBody trust={trust()} onOpen={onOpen} />);
    expect(screen.getAllByRole("listitem")).toHaveLength(4);
    const rows = screen.getAllByRole("button");
    expect(rows[0]?.textContent).toContain("agents_md");
    fireEvent.click(rows[0]!);
    expect(onOpen).toHaveBeenCalledWith();
    expect(screen.getByTestId("trust-popover-title").textContent).toBe("8 files changed");
  });
  it("retains the unread indicator and clickable category row for a removed-only zero-count surface", () => {
    const removed: ProjectTrust = {
      project_id: "project",
      unread_count: 1,
      review: {
        id: "review-removed",
        project_id: "project",
        changes: [{
          id: "chg-removed",
          root_id: "root",
          root_label: "Root",
          path: "AGENTS.md",
          surface_ids: ["agents_md"],
          kind: "removed",
          before: "prior guidance",
          after: "",
        }],
      },
      surfaces: [{
        id: "agents_md",
        label: "Instructions",
        count: 0,
        items: [],
        group: "steering",
        applying: true,
        device_enabled: true,
        project_enabled: true,
        seen: false,
      }],
    };
    expect(trustDotState(removed)).toBe("unseen");
    const onOpen = vi.fn();
    const { unmount } = render(() => <TrustPopoverBody trust={removed} onOpen={onOpen} />);
    const row = screen.getByTestId("trust-popover-row-agents_md");
    expect(row).toBeTruthy();
    fireEvent.click(row);
    expect(onOpen).toHaveBeenCalledTimes(1);
    unmount();

    const acknowledged: ProjectTrust = {
      ...removed,
      unread_count: 0,
      surfaces: [{ ...removed.surfaces[0]!, seen: true }],
    };
    expect(trustDotState(acknowledged)).toBe("seen");
    render(() => <TrustPopoverBody trust={acknowledged} onOpen={onOpen} />);
    expect(screen.getByTestId("trust-popover-row-agents_md")).toBeTruthy();
  });
});
