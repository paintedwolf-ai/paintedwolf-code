import { fireEvent, render, screen, waitFor, within } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import { createSettingsStore } from "../../../store/settings-store.ts";
import { assertNamedControl } from "../../../test/controls.ts";
import { createAppStore } from "../../../store/app-state.ts";
import { wireProject } from "../../../api/mocks/project-fixture.ts";
import { mockProjectsStore } from "../../../test/projects-fixture.ts";
import { EditReviewSettingsPanel } from "./EditReviewSettingsPanel.tsx";

describe("edit review drafts", () => {
  it("preserves the focused input and pending edit through a host refresh", () => {
    const store = createSettingsStore();
    const review = {
      scope: "global" as const,
      review_paths: [{ path: "src/**", tool: "" }],
      owned_review_paths: [{ path: "src/**", tool: "" }],
      inherited_review_paths: [],
      skips: [],
      revision: "rev-1",
      merged_from: [],
    };
    store.actions.setReview(review);
    const view = render(() => <EditReviewSettingsPanel client={{ updateReviewSettings: vi.fn() } as never}
      settingsStore={store} appStore={createAppStore()} projects={mockProjectsStore()} />);
    const input = assertNamedControl(screen.getByTestId("edit-review-path-0"), "textbox") as HTMLInputElement;
    input.focus();
    fireEvent.input(input, { target: { value: "src/components/**" } });
    expect(screen.getByTestId("edit-review-path-0")).toBe(input);
    store.actions.setReview({ ...review, review_paths: [{ path: "src/**", tool: "" }], owned_review_paths: [{ path: "src/**", tool: "" }] });
    expect(document.activeElement).toBe(input);
    expect(input.value).toBe("src/components/**");
    view.unmount();
  });

  it("shows an unreadable review.yaml and locks the paths until it is fixed", () => {
    const store = createSettingsStore();
    const update = vi.fn();
    const project = wireProject("/fixture", "project");
    const projects = mockProjectsStore([project]);
    store.actions.setReview({
      scope: "project" as const,
      review_paths: [{ path: "**", reason: "Every edit asks for review" }],
      owned_review_paths: [{ path: "**", reason: "Every edit asks for review" }],
      inherited_review_paths: [],
      skips: [],
      revision: "rev-broken",
      merged_from: ["bundled"],
      rejected: [{ code: "project_unreadable", detail: ".paintedwolf/review.yaml: unknown field reson" }],
    });
    const view = render(() => <EditReviewSettingsPanel alwaysProjectScope projectId={project.id}
      client={{ updateReviewSettings: update } as never}
      settingsStore={store} appStore={createAppStore()} projects={projects} />);
    const alert = screen.getByTestId("edit-review-rejected");
    expect(alert.getAttribute("role")).toBe("alert");
    expect(alert.textContent).toContain(".paintedwolf/review.yaml: unknown field reson");
    const input = screen.getByTestId("edit-review-path-0") as HTMLInputElement;
    expect(input.closest("fieldset")?.disabled).toBe(true);
    fireEvent.click(screen.getByTestId("edit-review-add-rule"));
    expect(update).not.toHaveBeenCalled();
    view.unmount();
  });

  it("saves only the project's own rules beside the ones it inherits", async () => {
    const store = createSettingsStore();
    const review = {
      scope: "project" as const,
      review_paths: [{ path: "bundled/**" }, { path: "global/**" }, { path: "own/**" }],
      owned_review_paths: [{ path: "own/**" }],
      inherited_review_paths: [
        { rule: { path: "bundled/**" }, origin: "bundled" as const },
        { rule: { path: "global/**" }, origin: "global" as const, file: "/config/review.yaml" },
      ],
      skips: [{ id: "skip-1", path: "own/a.go" }],
      revision: "rev-1",
      merged_from: ["bundled", "global", "project"],
    };
    store.actions.setReview(review);
    const updateReviewSettings = vi.fn().mockResolvedValue({ ...review, revision: "rev-2" });
    const deleteReviewSkip = vi.fn().mockResolvedValue(undefined);
    const getReviewSettings = vi.fn().mockResolvedValue({ ...review, skips: [] });
    const project = wireProject("/fixture", "project");
    const projects = mockProjectsStore([project]);
    const view = render(() => <EditReviewSettingsPanel alwaysProjectScope projectId={project.id}
      client={{ updateReviewSettings, deleteReviewSkip, getReviewSettings } as never}
      settingsStore={store} appStore={createAppStore()} projects={projects} />);
    const inheritedSection = screen.getByTestId("edit-review-inherited");
    expect(inheritedSection.textContent).toContain("bundled/**");
    expect(inheritedSection.textContent).toContain("global/**");
    expect(inheritedSection.textContent).toContain("Built in");
    expect(inheritedSection.textContent).toContain("All projects");
    const own = screen.getByTestId("edit-review-path-0");
    fireEvent.input(own, { target: { value: "own/src/**" } });
    fireEvent.blur(own);
    await waitFor(() => expect(updateReviewSettings).toHaveBeenCalled());
    expect(updateReviewSettings.mock.calls[0]?.[0].review_paths.map((rule: { path: string }) => rule.path)).toEqual(["own/src/**"]);

    fireEvent.click(within(screen.getByTestId("edit-review-skips")).getByRole("button"));
    await waitFor(() => expect(screen.queryByTestId("edit-review-skips")).toBeNull());
    expect(deleteReviewSkip).toHaveBeenCalledExactlyOnceWith("skip-1", project.id);
    view.unmount();
  });
});
