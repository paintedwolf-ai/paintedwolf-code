import { fireEvent, render, screen } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import type { AppNotice } from "../notices/notice-model.ts";
import { ProjectNoticeGroup } from "./ProjectNoticeGroup.tsx";

describe("ProjectNoticeGroup", () => {
  it("renders notice interaction actions such as watch Open in Activity and respects dismiss", () => {
    const openActivity = vi.fn();
    const keepOpenAction = vi.fn();
    const dismiss = vi.fn();
    const notice: AppNotice = {
      id: "watch-paused-1",
      severity: "warning",
      title: "Watch paused",
      message: "The watch hit a limit and paused.",
      createdAt: 1,
      scope: { kind: "project", projectId: "proj-1" },
      interaction: {
        actions: [
          {
            id: "open-activity",
            label: "Open in Activity",
            variant: "primary",
            dismiss: true,
            run: openActivity,
          },
          {
            id: "inspect-log",
            label: "Inspect log",
            variant: "secondary",
            dismiss: false,
            run: keepOpenAction,
          },
        ],
      },
    };

    render(() => (
      <ProjectNoticeGroup
        projectId="proj-1"
        projectName="Alpha"
        notices={[notice]}
        onOpenProject={() => {}}
        onDismiss={dismiss}
      />
    ));

    const primary = screen.getByTestId("project-notice-action");
    expect(primary.textContent).toBe("Open in Activity");
    const secondary = screen.getByTestId("project-notice-action-secondary");
    expect(secondary.textContent).toBe("Inspect log");

    fireEvent.click(secondary);
    expect(keepOpenAction).toHaveBeenCalledTimes(1);
    expect(dismiss).not.toHaveBeenCalled();

    fireEvent.click(primary);
    expect(openActivity).toHaveBeenCalledTimes(1);
    expect(dismiss).toHaveBeenCalledTimes(1);
    expect(dismiss).toHaveBeenCalledWith("watch-paused-1");
  });
});
