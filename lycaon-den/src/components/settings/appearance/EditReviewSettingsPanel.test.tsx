import { createSignal, flush } from "solid-js";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import { createSettingsStore } from "../../../store/settings-store.ts";
import { assertNamedControl } from "../../../test/controls.ts";
import { createAppStore } from "../../../store/app-state.ts";
import { mockProjectsStore } from "../../../test/projects-fixture.ts";
import type { ReviewSettingsResponse } from "../../../api/types.ts";
import { wireProject } from "../../../api/mocks/project-fixture.ts";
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
    store.actions.setReview(review, undefined);
    const view = render(() => <EditReviewSettingsPanel client={{ updateReviewSettings: vi.fn() } as never}
      settingsStore={store} appStore={createAppStore()} projects={mockProjectsStore()} />);
    const input = assertNamedControl(screen.getByTestId("edit-review-path-0"), "textbox") as HTMLInputElement;
    input.focus();
    fireEvent.input(input, { target: { value: "src/components/**" } });
    expect(screen.getByTestId("edit-review-path-0")).toBe(input);
    store.actions.setReview({ ...review, review_paths: [{ path: "src/**", tool: "" }] }, undefined);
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
    }, undefined);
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
    }, undefined);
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
      store.actions.setReview(baseReview, undefined);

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

  it("shows project B's rules and does not save to B when switching from A while A's save is in flight", async () => {
    vi.useFakeTimers();
    try {
      const projectA = wireProject("/tmp/project-a", "proj-a", "project-a");
      const projectB = wireProject("/tmp/project-b", "proj-b", "project-b");
      const reviewA = {
        scope: "project" as const,
        revision: "rev-a1",
        review_paths: [{ path: "a/**", tool: "" }],
        owned_review_paths: [{ path: "a/**", tool: "" }],
        inherited_review_paths: [],
        merged_from: [],
      };
      const reviewB = {
        scope: "project" as const,
        revision: "rev-b1",
        review_paths: [{ path: "b/**", tool: "" }],
        owned_review_paths: [{ path: "b/**", tool: "" }],
        inherited_review_paths: [],
        merged_from: [],
      };
      const store = createSettingsStore();
      store.actions.setReview(reviewA, projectA.id);

      let resolveSaveA!: (value: typeof reviewA) => void;
      const updateReviewSettings = vi.fn().mockImplementation(
        (_payload: unknown, projectId?: string) => {
          if (projectId === projectA.id) {
            return new Promise((resolve) => { resolveSaveA = resolve; });
          }
          return Promise.resolve(reviewB);
        },
      );

      const [projectId, setProjectId] = createSignal(projectA.id);
      const view = render(() => (
        <EditReviewSettingsPanel
          client={{ updateReviewSettings } as never}
          settingsStore={store}
          appStore={createAppStore()}
          projects={mockProjectsStore([projectA, projectB])}
          projectId={projectId()}
          alwaysProjectScope
        />
      ));

      const input = assertNamedControl(screen.getByTestId("edit-review-path-0"), "textbox") as HTMLInputElement;
      expect(input.value).toBe("a/**");

      // Edit project A and start A's save (held in flight).
      fireEvent.input(input, { target: { value: "a-edited/**" } });
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenCalledTimes(1);
      expect(updateReviewSettings).toHaveBeenLastCalledWith(
        { review_paths: [{ path: "a-edited/**", tool: "" }], expected_revision: "rev-a1" },
        projectA.id,
      );

      // Switch to project B before B's review has arrived, then deliver B's review.
      setProjectId(projectB.id);
      flush();
      store.actions.setReview(reviewB, projectB.id);
      flush();

      // Finish A's save and advance past autosave debounce.
      resolveSaveA({
        ...reviewA,
        revision: "rev-a2",
        review_paths: [{ path: "a-edited/**", tool: "" }],
        owned_review_paths: [{ path: "a-edited/**", tool: "" }],
      });
      await Promise.resolve();
      await Promise.resolve();
      flush();
      await vi.advanceTimersByTimeAsync(450);

      const inputB = assertNamedControl(screen.getByTestId("edit-review-path-0"), "textbox") as HTMLInputElement;
      expect(inputB.value).toBe("b/**");
      expect(updateReviewSettings).toHaveBeenCalledTimes(1);
      view.unmount();
    } finally {
      vi.useRealTimers();
    }
  });

  it("loads project B while project A's trailing save runs and never stores an empty set over B", async () => {
    vi.useFakeTimers();
    try {
      const f = renderTwoProjects();
      f.type("a-1/**");
      await vi.advanceTimersByTimeAsync(450);
      f.type("a-2/**");
      f.open(f.projectB.id);
      await f.replies[0]!(reviewOf("a-1/**", "rev-a2"));
      expect(f.updateReviewSettings).toHaveBeenLastCalledWith(
        { review_paths: [{ path: "a-2/**", tool: "" }], expected_revision: "rev-a2" },
        f.projectA.id,
      );

      // B's rules arrive while A's trailing save is still running.
      f.store.actions.setReview(reviewOf("b/**", "rev-b1"), f.projectB.id);
      flush();
      expect(f.path()).toBe("b/**");
      await f.replies[1]!(reviewOf("a-2/**", "rev-a3"));
      await vi.advanceTimersByTimeAsync(900);
      expect(f.path()).toBe("b/**");
      expect(f.updateReviewSettings.mock.calls.map(([, projectId]) => projectId))
        .toEqual([f.projectA.id, f.projectA.id]);
      f.view.unmount();
    } finally {
      vi.useRealTimers();
    }
  });

  it("shows project A's rules again after a switch to B and back before B has answered", () => {
    const f = renderTwoProjects();
    f.open(f.projectB.id);
    expect(f.path()).toBeUndefined();
    f.open(f.projectA.id);
    expect(f.path()).toBe("a/**");
    f.view.unmount();
  });
});

function reviewOf(path: string, revision: string): ReviewSettingsResponse {
  return {
    scope: "project",
    revision,
    review_paths: [{ path, tool: "" }],
    owned_review_paths: [{ path, tool: "" }],
    inherited_review_paths: [],
    merged_from: [],
  };
}

function renderTwoProjects() {
  const projectA = wireProject("/tmp/project-a", "proj-a", "project-a");
  const projectB = wireProject("/tmp/project-b", "proj-b", "project-b");
  const store = createSettingsStore();
  store.actions.setReview(reviewOf("a/**", "rev-a1"), projectA.id);
  const replies: Array<(review: ReviewSettingsResponse) => Promise<void>> = [];
  const updateReviewSettings = vi.fn((_update: unknown, _projectId?: string) =>
    new Promise<ReviewSettingsResponse>((resolve) => {
      replies.push(async (review) => {
        resolve(review);
        await vi.advanceTimersByTimeAsync(0);
        flush();
      });
    }));
  const [projectId, setProjectId] = createSignal(projectA.id);
  const view = render(() => (
    <EditReviewSettingsPanel
      client={{ updateReviewSettings } as never}
      settingsStore={store}
      appStore={createAppStore()}
      projects={mockProjectsStore([projectA, projectB])}
      projectId={projectId()}
      alwaysProjectScope
    />
  ));
  flush();
  return {
    projectA,
    projectB,
    store,
    replies,
    updateReviewSettings,
    view,
    path: () => (screen.queryByTestId("edit-review-path-0") as HTMLInputElement | null)?.value,
    type: (value: string) => {
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value } });
      flush();
    },
    open: (id: string) => { setProjectId(id); flush(); },
  };
}
