import { flush } from "solid-js";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import { createSettingsStore } from "../../../store/settings-store.ts";
import { assertNamedControl } from "../../../test/controls.ts";
import { createAppStore } from "../../../store/app-state.ts";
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
      merged_from: [],
    };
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
      scope: "global" as const,
      review_paths: [{ path: "**", reason: "Every edit asks for review" }],
      owned_review_paths: [],
      inherited_review_paths: [{ path: "**", reason: "Every edit asks for review" }],
      merged_from: ["bundled"],
      rejected: [{ code: "project_unreadable", detail: ".paintedwolf/review.yaml: unknown field reson" }],
    });
    const view = render(() => <EditReviewSettingsPanel client={{ updateReviewSettings: update } as never}
      settingsStore={store} appStore={createAppStore()} projects={mockProjectsStore()} />);
    const alert = screen.getByTestId("edit-review-rejected");
    expect(alert.getAttribute("role")).toBe("alert");
    expect(alert.textContent).toContain(".paintedwolf/review.yaml: unknown field reson");
    expect(screen.queryByTestId("edit-review-path-0")).toBeNull();
    const addBtn = screen.getByTestId("edit-review-add-rule") as HTMLButtonElement;
    expect(addBtn.disabled || Boolean(addBtn.closest("fieldset")?.disabled)).toBe(true);
    fireEvent.click(addBtn);
    expect(update).not.toHaveBeenCalled();

    // When owned rules are present alongside a rejected file, their inputs stay locked/disabled.
    store.actions.setReview({
      scope: "global" as const,
      review_paths: [{ path: "src/**", reason: "Local rule" }],
      owned_review_paths: [{ path: "src/**", reason: "Local rule" }],
      inherited_review_paths: [],
      merged_from: ["global"],
      rejected: [{ code: "project_unreadable", detail: ".paintedwolf/review.yaml: unknown field reson" }],
    });
    flush();
    const input = screen.getByTestId("edit-review-path-0") as HTMLInputElement;
    expect(input.closest("fieldset")?.disabled).toBe(true);
    expect(update).not.toHaveBeenCalled();
    view.unmount();
  });

  it("preserves a revert made while an edit save is in flight and persists the reverted value", async () => {
    vi.useFakeTimers();
    try {
      const store = createSettingsStore();
      const baseReview = {
        scope: "global" as const,
        revision: "rev-1",
        review_paths: [{ path: "src/**", tool: "" }],
        owned_review_paths: [{ path: "src/**", tool: "" }],
        inherited_review_paths: [],
        merged_from: [],
      };
      store.actions.setReview(baseReview);

      let resolveFirst!: (value: typeof baseReview) => void;
      let resolveSecond!: (value: typeof baseReview) => void;
      const updateReviewSettings = vi.fn()
        .mockImplementationOnce(() => new Promise((resolve) => { resolveFirst = resolve; }))
        .mockImplementationOnce(() => new Promise((resolve) => { resolveSecond = resolve; }));

      const view = render(() => (
        <EditReviewSettingsPanel
          client={{ updateReviewSettings } as never}
          settingsStore={store}
          appStore={createAppStore()}
          projects={mockProjectsStore()}
        />
      ));

      const input = assertNamedControl(screen.getByTestId("edit-review-path-0"), "textbox") as HTMLInputElement;
      expect(input.value).toBe("src/**");

      // Edit A -> B and let auto-save start saving B.
      fireEvent.input(input, { target: { value: "infra/**" } });
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenCalledTimes(1);
      expect(updateReviewSettings).toHaveBeenNthCalledWith(
        1,
        { review_paths: [{ path: "infra/**", tool: "" }], expected_revision: "rev-1" },
        undefined,
      );

      // Revert B -> A while the save of B is still in flight.
      fireEvent.input(input, { target: { value: "src/**" } });
      expect(input.value).toBe("src/**");

      // The in-flight save of B succeeds: the reverted draft A must survive and be saved.
      resolveFirst({
        ...baseReview,
        revision: "rev-2",
        review_paths: [{ path: "infra/**", tool: "" }],
        owned_review_paths: [{ path: "infra/**", tool: "" }],
      });
      await Promise.resolve();
      await Promise.resolve();
      flush();
      expect(input.value).toBe("src/**");

      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenCalledTimes(2);
      expect(updateReviewSettings).toHaveBeenNthCalledWith(
        2,
        { review_paths: [{ path: "src/**", tool: "" }], expected_revision: "rev-2" },
        undefined,
      );

      resolveSecond({
        ...baseReview,
        revision: "rev-3",
        review_paths: [{ path: "src/**", tool: "" }],
        owned_review_paths: [{ path: "src/**", tool: "" }],
      });
      await Promise.resolve();
      await Promise.resolve();
      flush();
      expect(input.value).toBe("src/**");
      view.unmount();
    } finally {
      vi.useRealTimers();
    }
  });
});
