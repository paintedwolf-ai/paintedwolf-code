// @vitest-environment jsdom
import { createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { LycaonApiError } from "../../../api/http.ts";
import type { ReviewSettingsResponse } from "../../../api/types.ts";
import { createAppStore } from "../../../store/app-state.ts";
import { createSettingsStore } from "../../../store/settings-store.ts";
import { stubClient } from "../../../test/client-fixture.ts";
import { mockProjectsStore } from "../../../test/projects-fixture.ts";
import { EditReviewSettingsPanel } from "./EditReviewSettingsPanel.tsx";

beforeEach(() => {
  vi.clearAllMocks();
});

afterEach(() => {
  cleanup();
});

describe("EditReviewSettingsPanel layered ownership and revision guard", () => {
  it("does not auto-persist on load, keeps inherited rules read-only, and never copies global rules on repeated project edits", async () => {
    const updateReviewSettings = vi.fn(
      async (req: { review_paths?: ReviewSettingsResponse["review_paths"]; expected_revision?: string }): Promise<ReviewSettingsResponse> => ({
        scope: "project",
        review_paths: [{ tool: "write", path: "infra/**" }, ...(req.review_paths ?? [])],
        owned_review_paths: req.review_paths ?? [],
        inherited_review_paths: [{ tool: "write", path: "infra/**" }],
        revision: req.expected_revision === "rev-1" ? "rev-2" : "rev-3",
        merged_from: ["bundled", "global", "project"],
      }),
    );
    const client = stubClient({ updateReviewSettings });
    const appStore = createAppStore();
    const settingsStore = createSettingsStore();
    settingsStore.actions.setReview({
      scope: "project",
      review_paths: [
        { tool: "write", path: "infra/**" },
        { tool: "write", path: "src/a.ts" },
      ],
      owned_review_paths: [{ tool: "write", path: "src/a.ts" }],
      inherited_review_paths: [{ tool: "write", path: "infra/**" }],
      revision: "rev-1",
      merged_from: ["bundled", "global", "project"],
    });
    const projects = mockProjectsStore([
      { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
    ] as never);

    render(() => (
      <EditReviewSettingsPanel
        client={client}
        appStore={appStore}
        settingsStore={settingsStore}
        projects={projects}
        projectDir="/repo"
        alwaysProjectScope
      />
    ));
    flush();

    // Load must not auto-persist.
    await new Promise((resolve) => setTimeout(resolve, 60));
    expect(updateReviewSettings).not.toHaveBeenCalled();

    // Inherited rule is rendered read-only; editable input holds only project-owned rule.
    expect(screen.getByTestId("edit-review-inherited").textContent).toContain("infra/**");
    expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("src/a.ts");
    expect(screen.queryByTestId("edit-review-path-1")).toBeNull();

    // Repeated project edit adds a second project rule without copying global infra/**.
    fireEvent.click(screen.getByTestId("edit-review-add-rule"));
    flush();
    fireEvent.input(screen.getByTestId("edit-review-path-1"), { target: { value: "src/b.ts" } });
    flush();

    await waitFor(() => expect(updateReviewSettings).toHaveBeenCalledTimes(1));
    expect(updateReviewSettings).toHaveBeenCalledWith(
      {
        review_paths: [
          { tool: "write", path: "src/a.ts" },
          { tool: "", path: "src/b.ts" },
        ],
        expected_revision: "rev-1",
      },
      "proj-1",
    );
  });

  it("refreshes authoritative snapshot and surfaces conflict when a stale autosave hits 409 source_write_conflict", async () => {
    const refreshed: ReviewSettingsResponse = {
      scope: "project",
      review_paths: [{ tool: "write", path: "src/a.ts", disabled_until_at: "2026-12-29T10:00:00Z" }],
      owned_review_paths: [{ tool: "write", path: "src/a.ts", disabled_until_at: "2026-12-29T10:00:00Z" }],
      inherited_review_paths: [],
      revision: "rev-after-skip",
      merged_from: ["bundled", "project"],
    };
    const updateReviewSettings = vi.fn().mockRejectedValueOnce(
      new LycaonApiError("review settings changed", 409, "source_write_conflict"),
    );
    const getReviewSettings = vi.fn().mockResolvedValueOnce(refreshed);
    const client = stubClient({ updateReviewSettings, getReviewSettings });
    const appStore = createAppStore();
    const settingsStore = createSettingsStore();
    settingsStore.actions.setReview({
      scope: "project",
      review_paths: [{ tool: "write", path: "src/a.ts" }],
      owned_review_paths: [{ tool: "write", path: "src/a.ts" }],
      inherited_review_paths: [],
      revision: "rev-stale",
      merged_from: ["bundled", "project"],
    });
    const projects = mockProjectsStore([
      { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
    ] as never);

    render(() => (
      <EditReviewSettingsPanel
        client={client}
        appStore={appStore}
        settingsStore={settingsStore}
        projects={projects}
        projectDir="/repo"
        alwaysProjectScope
      />
    ));
    flush();

    fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/edited.ts" } });
    flush();

    await waitFor(() => expect(getReviewSettings).toHaveBeenCalledWith("proj-1"));
    expect(settingsStore.state.review?.revision).toBe("rev-after-skip");
    expect(settingsStore.state.error).toContain("review settings changed");
  });

  it("does not carry drafts across scope switches", async () => {
    const updateReviewSettings = vi.fn();
    const client = stubClient({ updateReviewSettings });
    const appStore = createAppStore();
    const settingsStore = createSettingsStore();
    const [scopeDir, setScopeDir] = createSignal<string | undefined>("/repo");
    const [projectOnly, setProjectOnly] = createSignal(true);

    settingsStore.actions.setReview({
      scope: "project",
      review_paths: [{ tool: "write", path: "src/project-only.ts" }],
      owned_review_paths: [{ tool: "write", path: "src/project-only.ts" }],
      inherited_review_paths: [],
      revision: "rev-p",
      merged_from: ["bundled", "project"],
    });
    const projects = mockProjectsStore([
      { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
    ] as never);

    render(() => (
      <EditReviewSettingsPanel
        client={client}
        appStore={appStore}
        settingsStore={settingsStore}
        projects={projects}
        projectDir={scopeDir()}
        alwaysProjectScope={projectOnly()}
      />
    ));
    flush();
    expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("src/project-only.ts");

    // Switch to global scope and load global review settings.
    setProjectOnly(false);
    setScopeDir(undefined);
    settingsStore.actions.setReview({
      scope: "global",
      review_paths: [{ tool: "write", path: "global/**" }],
      owned_review_paths: [{ tool: "write", path: "global/**" }],
      inherited_review_paths: [],
      revision: "rev-g",
      merged_from: ["bundled", "global"],
    });
    flush();

    expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("global/**");
    await new Promise((resolve) => setTimeout(resolve, 60));
    expect(updateReviewSettings).not.toHaveBeenCalled();
  });

  it("preserves same-scope A->B->A in-flight revert and persists durable final A when B succeeds", async () => {
    let resolveB!: (resp: ReviewSettingsResponse) => void;
    const bPending = new Promise<ReviewSettingsResponse>((resolve) => {
      resolveB = resolve;
    });
    const updateReviewSettings = vi
      .fn()
      .mockImplementationOnce(() => bPending)
      .mockImplementationOnce(
        async (req: { review_paths?: ReviewSettingsResponse["review_paths"]; expected_revision?: string }) => ({
          scope: "project" as const,
          review_paths: req.review_paths ?? [],
          owned_review_paths: req.review_paths ?? [],
          inherited_review_paths: [],
          revision: "rev-3",
          merged_from: ["bundled", "project"],
        }),
      );
    const client = stubClient({ updateReviewSettings });
    const appStore = createAppStore();
    const settingsStore = createSettingsStore();
    settingsStore.actions.setReview({
      scope: "project",
      review_paths: [{ tool: "write", path: "src/a.ts" }],
      owned_review_paths: [{ tool: "write", path: "src/a.ts" }],
      inherited_review_paths: [],
      revision: "rev-1",
      merged_from: ["bundled", "project"],
    });
    const projects = mockProjectsStore([
      { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
    ] as never);

    render(() => (
      <EditReviewSettingsPanel
        client={client}
        appStore={appStore}
        settingsStore={settingsStore}
        projects={projects}
        projectDir="/repo"
        alwaysProjectScope
      />
    ));
    flush();

    // Edit A -> B and wait for save B to be in-flight.
    fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/b.ts" } });
    flush();
    await waitFor(() => expect(updateReviewSettings).toHaveBeenCalledTimes(1));
    expect(updateReviewSettings).toHaveBeenNthCalledWith(
      1,
      { review_paths: [{ tool: "write", path: "src/b.ts" }], expected_revision: "rev-1" },
      "proj-1",
    );

    // While B is in-flight, revert B -> A.
    fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/a.ts" } });
    flush();
    expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("src/a.ts");

    // Resolve B with rev-2; editor must keep A and persist final A on top of rev-2.
    resolveB({
      scope: "project",
      review_paths: [{ tool: "write", path: "src/b.ts" }],
      owned_review_paths: [{ tool: "write", path: "src/b.ts" }],
      inherited_review_paths: [],
      revision: "rev-2",
      merged_from: ["bundled", "project"],
    });

    await waitFor(() => expect(updateReviewSettings).toHaveBeenCalledTimes(2));
    expect(updateReviewSettings).toHaveBeenNthCalledWith(
      2,
      { review_paths: [{ tool: "write", path: "src/a.ts" }], expected_revision: "rev-2" },
      "proj-1",
    );
    await waitFor(() => expect(settingsStore.state.review?.revision).toBe("rev-3"));
    expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("src/a.ts");
    expect(settingsStore.state.review?.owned_review_paths).toEqual([{ tool: "write", path: "src/a.ts" }]);
  });

  it("preserves same-scope A->B->A in-flight revert and keeps durable final A when B fails", async () => {
    let rejectB!: (err: Error) => void;
    const bPending = new Promise<ReviewSettingsResponse>((_resolve, reject) => {
      rejectB = reject;
    });
    const updateReviewSettings = vi.fn().mockImplementationOnce(() => bPending);
    const client = stubClient({ updateReviewSettings });
    const appStore = createAppStore();
    const settingsStore = createSettingsStore();
    settingsStore.actions.setReview({
      scope: "project",
      review_paths: [{ tool: "write", path: "src/a.ts" }],
      owned_review_paths: [{ tool: "write", path: "src/a.ts" }],
      inherited_review_paths: [],
      revision: "rev-1",
      merged_from: ["bundled", "project"],
    });
    const projects = mockProjectsStore([
      { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
    ] as never);

    render(() => (
      <EditReviewSettingsPanel
        client={client}
        appStore={appStore}
        settingsStore={settingsStore}
        projects={projects}
        projectDir="/repo"
        alwaysProjectScope
      />
    ));
    flush();

    // Edit A -> B and wait for save B to be in-flight.
    fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/b.ts" } });
    flush();
    await waitFor(() => expect(updateReviewSettings).toHaveBeenCalledTimes(1));

    // While B is in-flight, revert B -> A.
    fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/a.ts" } });
    flush();

    // Reject B; editor and store must remain durably at A with no extra save.
    rejectB(new Error("transient write failure"));
    await waitFor(() => expect(settingsStore.state.error).toContain("transient write failure"));
    await new Promise((resolve) => setTimeout(resolve, 60));

    expect(updateReviewSettings).toHaveBeenCalledTimes(1);
    expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("src/a.ts");
    expect(settingsStore.state.review?.owned_review_paths).toEqual([{ tool: "write", path: "src/a.ts" }]);
  });

  it("never displays or persists stale project A rules while awaiting project B review load", async () => {
    const updateReviewSettings = vi.fn();
    const client = stubClient({ updateReviewSettings });
    const appStore = createAppStore();
    const settingsStore = createSettingsStore();
    const [scopeDir, setScopeDir] = createSignal<string | undefined>("/repo-a");

    settingsStore.actions.setReview({
      scope: "project",
      review_paths: [
        { tool: "write", path: "global/**" },
        { tool: "write", path: "src/project-a.ts" },
      ],
      owned_review_paths: [{ tool: "write", path: "src/project-a.ts" }],
      inherited_review_paths: [{ tool: "write", path: "global/**" }],
      revision: "rev-a",
      merged_from: ["bundled", "global", "project"],
    });
    const projects = mockProjectsStore([
      { id: "proj-a", roots: [{ id: "root-a", path: "/repo-a", is_primary: true }] },
      { id: "proj-b", roots: [{ id: "root-b", path: "/repo-b", is_primary: true }] },
    ] as never);

    render(() => (
      <EditReviewSettingsPanel
        client={client}
        appStore={appStore}
        settingsStore={settingsStore}
        projects={projects}
        projectDir={scopeDir()}
        alwaysProjectScope
      />
    ));
    flush();
    expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("src/project-a.ts");

    // Switch to project B while settingsStore.state.review still holds stale project A review.
    setScopeDir("/repo-b");
    flush();

    // Project A's owned and inherited rules must not be displayed while awaiting project B.
    expect(screen.queryByTestId("edit-review-path-0")).toBeNull();
    expect(screen.queryByTestId("edit-review-inherited")).toBeNull();
    await new Promise((resolve) => setTimeout(resolve, 460));
    expect(updateReviewSettings).not.toHaveBeenCalled();

    // Once project B's authoritative review arrives, it displays cleanly without auto-persisting.
    settingsStore.actions.setReview({
      scope: "project",
      review_paths: [{ tool: "write", path: "src/project-b.ts" }],
      owned_review_paths: [{ tool: "write", path: "src/project-b.ts" }],
      inherited_review_paths: [],
      revision: "rev-b",
      merged_from: ["bundled", "project"],
    });
    flush();

    expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("src/project-b.ts");
    await new Promise((resolve) => setTimeout(resolve, 60));
    expect(updateReviewSettings).not.toHaveBeenCalled();
  });
});
