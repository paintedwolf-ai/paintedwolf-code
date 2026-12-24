import { fireEvent, render, screen, waitFor, within } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import { createSettingsStore } from "../../../store/settings-store.ts";
import { assertNamedControl } from "../../../test/controls.ts";
import { createAppStore } from "../../../store/app-state.ts";
import { wireProject } from "../../../api/mocks/project-fixture.ts";
import { mockProjectsStore } from "../../../test/projects-fixture.ts";
import { LycaonApiError } from "../../../api/http.ts";
import { API_ERROR_CODE } from "../../../api/vocab.generated.ts";
import { EditReviewSettingsPanel } from "./EditReviewSettingsPanel.tsx";

describe("edit review drafts", () => {
  it("preserves the focused input and pending edit through a host refresh", () => {
    const store = createSettingsStore();
    const review = { scope: "global" as const, review_paths: [{ path: "src/**", tool: "" }], review_paths_version: "v1", inherited_review_paths: [], skips: [], merged_from: [] };
    store.actions.setReview(review);
    const view = render(() => <EditReviewSettingsPanel client={{ updateReviewSettings: vi.fn() } as never}
      settingsStore={store} appStore={createAppStore()} projects={mockProjectsStore()} />);
    const input = assertNamedControl(screen.getByTestId("edit-review-path-0"), "textbox") as HTMLInputElement;
    input.focus();
    fireEvent.input(input, { target: { value: "src/components/**" } });
    expect(screen.getByTestId("edit-review-path-0")).toBe(input);
    store.actions.setReview({ ...review, review_paths: [{ path: "src/**", tool: "" }] });
    expect(document.activeElement).toBe(input);
    expect(input.value).toBe("src/components/**");
    view.unmount();
  });

  it("shows an unreadable review.yaml and locks the paths until it is fixed", () => {
    const store = createSettingsStore();
    const update = vi.fn();
    store.actions.setReview({
      scope: "project" as const,
      review_paths: [{ path: "**", reason: "Every edit asks for review" }],
      review_paths_version: "v1",
      inherited_review_paths: [],
      skips: [],
      merged_from: ["bundled"],
      rejected: [{ code: "project_unreadable", detail: ".paintedwolf/review.yaml: unknown field reson" }],
    });
    const view = render(() => <EditReviewSettingsPanel client={{ updateReviewSettings: update } as never}
      settingsStore={store} appStore={createAppStore()} projects={mockProjectsStore()} />);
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
      review_paths: [{ path: "own/**" }],
      review_paths_version: "v1",
      inherited_review_paths: [
        { rule: { path: "bundled/**" }, origin: "bundled" as const },
        { rule: { path: "global/**" }, origin: "global" as const, file: "/config/review.yaml" },
      ],
      skips: [{ id: "skip-1", path: "own/a.go" }],
      merged_from: ["bundled", "global", "project"],
    };
    store.actions.setReview(review);
    const updateReviewSettings = vi.fn().mockResolvedValue(review);
    const deleteReviewSkip = vi.fn().mockResolvedValue({ ...review, skips: [] });
    const project = wireProject("/fixture", "project");
    const projects = mockProjectsStore([project]);
    const view = render(() => <EditReviewSettingsPanel alwaysProjectScope projectDir={project.roots?.[0]?.path}
      client={{ updateReviewSettings, deleteReviewSkip } as never}
      settingsStore={store} appStore={createAppStore()} projects={projects} />);
    for (const row of screen.getAllByTestId("edit-review-inherited")) {
      for (const input of row.querySelectorAll("input")) expect(input.disabled).toBe(true);
    }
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

  it("saves on the rules an edit was made on, and shows the stored ones when they are newer", async () => {
    const store = createSettingsStore();
    const review = {
      scope: "global" as const, review_paths: [{ path: "src/**" }], review_paths_version: "v1",
      inherited_review_paths: [], skips: [], merged_from: ["global"],
    };
    const newer = { ...review, review_paths: [{ path: "src/**" }, { path: "deploy/**" }], review_paths_version: "v2" };
    store.actions.setReview(review);
    const refused = new LycaonApiError("changed", 409, API_ERROR_CODE.SETTINGS_CHANGED);
    const updateReviewSettings = vi.fn().mockRejectedValue(refused);
    const view = render(() => <EditReviewSettingsPanel
      client={{ updateReviewSettings, getReviewSettings: vi.fn().mockResolvedValue(newer) } as never}
      settingsStore={store} appStore={createAppStore()} projects={mockProjectsStore()} />);
    fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "lib/**" } });
    store.actions.setReview(newer);
    await waitFor(() => expect(updateReviewSettings).toHaveBeenCalled());
    expect(updateReviewSettings.mock.calls[0]?.[0].review_paths_version).toBe("v1");
    await waitFor(() => expect(screen.getAllByTestId(/^edit-review-path-/)
      .map((input) => (input as HTMLInputElement).value)).toEqual(["src/**", "deploy/**"]));
    expect(updateReviewSettings).toHaveBeenCalledOnce();
    view.unmount();
  });
});
