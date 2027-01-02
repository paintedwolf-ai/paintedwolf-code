// @vitest-environment jsdom
import { createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { LycaonApiError } from "../../../api/http.ts";
import { API_ERROR_CODE } from "../../../api/vocab.generated.ts";
import type { Project, ReviewSettingsResponse } from "../../../api/types.ts";
import { wireProject } from "../../../api/mocks/project-fixture.ts";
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
    vi.useFakeTimers();
    try {
      const updateReviewSettings = vi.fn(
        async (req: { review_paths?: ReviewSettingsResponse["review_paths"]; expected_revision?: string }): Promise<ReviewSettingsResponse> => ({
          scope: "project",
          review_paths: [{ tool: "write", path: "infra/**" }, ...(req.review_paths ?? [])],
          owned_review_paths: req.review_paths ?? [],
          inherited_review_paths: [{ rule: { tool: "write", path: "infra/**" }, origin: "global" }],
          skips: [],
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
        inherited_review_paths: [{ rule: { tool: "write", path: "infra/**" }, origin: "global" }],
        skips: [],
        revision: "rev-1",
        merged_from: ["bundled", "global", "project"],
      }, "proj-1");
      const projects = mockProjectsStore([
        { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
      ] as never);

      render(() => (
        <EditReviewSettingsPanel
          client={client}
          appStore={appStore}
          settingsStore={settingsStore}
          projects={projects}
          projectId="proj-1"
          alwaysProjectScope
        />
      ));
      flush();

      // Load must not auto-persist.
      await vi.advanceTimersByTimeAsync(450);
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

      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenCalledTimes(1);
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
    } finally {
      vi.useRealTimers();
    }
  });

  it("refreshes authoritative snapshot and surfaces conflict when a stale autosave hits 409 source_write_conflict", async () => {
    const refreshed: ReviewSettingsResponse = {
      scope: "project",
      review_paths: [{ tool: "write", path: "src/a.ts", disabled_until_at: "2026-12-29T10:00:00Z" }],
      owned_review_paths: [{ tool: "write", path: "src/a.ts", disabled_until_at: "2026-12-29T10:00:00Z" }],
      inherited_review_paths: [],
      skips: [],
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
      skips: [],
      revision: "rev-stale",
      merged_from: ["bundled", "project"],
    }, "proj-1");
    const projects = mockProjectsStore([
      { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
    ] as never);

    render(() => (
      <EditReviewSettingsPanel
        client={client}
        appStore={appStore}
        settingsStore={settingsStore}
        projects={projects}
        projectId="proj-1"
        alwaysProjectScope
      />
    ));
    flush();

    fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/edited.ts" } });
    flush();

    await waitFor(() => {
      expect(getReviewSettings).toHaveBeenCalledWith("proj-1");
      expect(settingsStore.state.review?.revision).toBe("rev-after-skip");
      expect(settingsStore.state.error).toContain("review settings changed");
    });
    // The other window's rules do not replace the typed text; the person decides.
    expect(screen.getByTestId("edit-review-changed-elsewhere")).toBeTruthy();
    expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("src/edited.ts");
  });

  it("does not carry drafts across scope switches", async () => {
    vi.useFakeTimers();
    try {
      const updateReviewSettings = vi.fn();
      const client = stubClient({ updateReviewSettings });
      const appStore = createAppStore();
      const settingsStore = createSettingsStore();
      const [scopeProjectId, setScopeProjectId] = createSignal<string | undefined>("proj-1");
      const [projectOnly, setProjectOnly] = createSignal(true);

      settingsStore.actions.setReview({
        scope: "project",
        review_paths: [{ tool: "write", path: "src/project-only.ts" }],
        owned_review_paths: [{ tool: "write", path: "src/project-only.ts" }],
        inherited_review_paths: [],
        skips: [],
        revision: "rev-p",
        merged_from: ["bundled", "project"],
      }, "proj-1");
      const projects = mockProjectsStore([
        { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
      ] as never);

      render(() => (
        <EditReviewSettingsPanel
          client={client}
          appStore={appStore}
          settingsStore={settingsStore}
          projects={projects}
          projectId={scopeProjectId()}
          alwaysProjectScope={projectOnly()}
        />
      ));
      flush();
      expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("src/project-only.ts");

      // Switch to global scope and load global review settings.
      setProjectOnly(false);
      setScopeProjectId(undefined);
      settingsStore.actions.setReview({
        scope: "global",
        review_paths: [{ tool: "write", path: "global/**" }],
        owned_review_paths: [{ tool: "write", path: "global/**" }],
        inherited_review_paths: [],
        skips: [],
        revision: "rev-g",
        merged_from: ["bundled", "global"],
      }, undefined);
      flush();

      expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("global/**");
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).not.toHaveBeenCalled();
    } finally {
      vi.useRealTimers();
    }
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
          skips: [],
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
      skips: [],
      revision: "rev-1",
      merged_from: ["bundled", "project"],
    }, "proj-1");
    const projects = mockProjectsStore([
      { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
    ] as never);

    render(() => (
      <EditReviewSettingsPanel
        client={client}
        appStore={appStore}
        settingsStore={settingsStore}
        projects={projects}
        projectId="proj-1"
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
      skips: [],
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
    vi.useFakeTimers();
    try {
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
        skips: [],
        revision: "rev-1",
        merged_from: ["bundled", "project"],
      }, "proj-1");
      const projects = mockProjectsStore([
        { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
      ] as never);

      render(() => (
        <EditReviewSettingsPanel
          client={client}
          appStore={appStore}
          settingsStore={settingsStore}
          projects={projects}
          projectId="proj-1"
          alwaysProjectScope
        />
      ));
      flush();

      // Edit A -> B and wait for save B to be in-flight.
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/b.ts" } });
      flush();
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenCalledTimes(1);

      // While B is in-flight, revert B -> A.
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/a.ts" } });
      flush();

      // Reject B; editor and store must remain durably at A with no extra save.
      rejectB(new Error("transient write failure"));
      await vi.advanceTimersByTimeAsync(450);

      expect(settingsStore.state.error).toContain("transient write failure");
      expect(updateReviewSettings).toHaveBeenCalledTimes(1);
      expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("src/a.ts");
      expect(settingsStore.state.review?.owned_review_paths).toEqual([{ tool: "write", path: "src/a.ts" }]);
    } finally {
      vi.useRealTimers();
    }
  });

  it("never displays or persists stale project A rules while awaiting project B review load", async () => {
    vi.useFakeTimers();
    try {
      const updateReviewSettings = vi.fn();
      const client = stubClient({ updateReviewSettings });
      const appStore = createAppStore();
      const settingsStore = createSettingsStore();
      const [scopeProjectId, setScopeProjectId] = createSignal<string | undefined>("proj-a");

      settingsStore.actions.setReview({
        scope: "project",
        review_paths: [
          { tool: "write", path: "global/**" },
          { tool: "write", path: "src/project-a.ts" },
        ],
        owned_review_paths: [{ tool: "write", path: "src/project-a.ts" }],
        inherited_review_paths: [{ rule: { tool: "write", path: "global/**" }, origin: "global" }],
        skips: [],
        revision: "rev-a",
        merged_from: ["bundled", "global", "project"],
      }, "proj-a");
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
          projectId={scopeProjectId()}
          alwaysProjectScope
        />
      ));
      flush();
      expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("src/project-a.ts");

      // Switch to project B while settingsStore.state.review still holds stale project A review.
      setScopeProjectId("proj-b");
      flush();

      // Project A's owned and inherited rules must not be displayed while awaiting project B.
      expect(screen.queryByTestId("edit-review-path-0")).toBeNull();
      expect(screen.queryByTestId("edit-review-inherited")).toBeNull();
      await vi.advanceTimersByTimeAsync(900);
      expect(updateReviewSettings).not.toHaveBeenCalled();

      // Once project B's authoritative review arrives, it displays cleanly without auto-persisting.
      settingsStore.actions.setReview({
        scope: "project",
        review_paths: [{ tool: "write", path: "src/project-b.ts" }],
        owned_review_paths: [{ tool: "write", path: "src/project-b.ts" }],
        inherited_review_paths: [],
        skips: [],
        revision: "rev-b",
        merged_from: ["bundled", "project"],
      }, "proj-b");
      flush();

      expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("src/project-b.ts");
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).not.toHaveBeenCalled();
    } finally {
      vi.useRealTimers();
    }
  });

  it("does not retry an unchanged rejected draft across debounce windows, and saves a subsequent edit C once", async () => {
    vi.useFakeTimers();
    try {
      const updateReviewSettings = vi
        .fn()
        .mockRejectedValueOnce(new Error("disk write failed"))
        .mockResolvedValueOnce({
          scope: "project",
          review_paths: [{ tool: "write", path: "src/c.ts" }],
          owned_review_paths: [{ tool: "write", path: "src/c.ts" }],
          inherited_review_paths: [],
          skips: [],
          revision: "rev-2",
          merged_from: ["bundled", "project"],
        });
      const client = stubClient({ updateReviewSettings });
      const appStore = createAppStore();
      const settingsStore = createSettingsStore();
      settingsStore.actions.setReview({
        scope: "project",
        review_paths: [{ tool: "write", path: "src/a.ts" }],
        owned_review_paths: [{ tool: "write", path: "src/a.ts" }],
        inherited_review_paths: [],
        skips: [],
        revision: "rev-1",
        merged_from: ["bundled", "project"],
      }, "proj-1");
      const projects = mockProjectsStore([
        { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
      ] as never);

      render(() => (
        <EditReviewSettingsPanel
          client={client}
          appStore={appStore}
          settingsStore={settingsStore}
          projects={projects}
          projectId="proj-1"
          alwaysProjectScope
        />
      ));
      flush();

      // Edit A -> B; first write rejects.
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/b.ts" } });
      flush();
      await vi.advanceTimersByTimeAsync(450);

      expect(updateReviewSettings).toHaveBeenCalledTimes(1);
      expect(settingsStore.state.error).toContain("disk write failed");
      expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("src/b.ts");

      // Advance across several debounce windows: must issue zero recurring writes and keep error visible.
      await vi.advanceTimersByTimeAsync(450);
      await vi.advanceTimersByTimeAsync(450);
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenCalledTimes(1);
      expect(settingsStore.state.error).toContain("disk write failed");
      expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("src/b.ts");

      // New edit C clears failed state and saves once.
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/c.ts" } });
      flush();
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenCalledTimes(2);
      expect(updateReviewSettings).toHaveBeenNthCalledWith(
        2,
        { review_paths: [{ tool: "write", path: "src/c.ts" }], expected_revision: "rev-1" },
        "proj-1",
      );
      expect(settingsStore.state.error).toBeUndefined();
      expect(settingsStore.state.review?.owned_review_paths).toEqual([{ tool: "write", path: "src/c.ts" }]);

      await vi.advanceTimersByTimeAsync(900);
      expect(updateReviewSettings).toHaveBeenCalledTimes(2);
    } finally {
      vi.useRealTimers();
    }
  });

  it("saves a new edit C made while B is in-flight once after B rejects", async () => {
    vi.useFakeTimers();
    try {
      let rejectB!: (err: Error) => void;
      const bPending = new Promise<ReviewSettingsResponse>((_resolve, reject) => {
        rejectB = reject;
      });
      const updateReviewSettings = vi
        .fn()
        .mockImplementationOnce(() => bPending)
        .mockResolvedValueOnce({
          scope: "project",
          review_paths: [{ tool: "write", path: "src/c.ts" }],
          owned_review_paths: [{ tool: "write", path: "src/c.ts" }],
          inherited_review_paths: [],
          skips: [],
          revision: "rev-2",
          merged_from: ["bundled", "project"],
        });
      const client = stubClient({ updateReviewSettings });
      const appStore = createAppStore();
      const settingsStore = createSettingsStore();
      settingsStore.actions.setReview({
        scope: "project",
        review_paths: [{ tool: "write", path: "src/a.ts" }],
        owned_review_paths: [{ tool: "write", path: "src/a.ts" }],
        inherited_review_paths: [],
        skips: [],
        revision: "rev-1",
        merged_from: ["bundled", "project"],
      }, "proj-1");
      const projects = mockProjectsStore([
        { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
      ] as never);

      render(() => (
        <EditReviewSettingsPanel
          client={client}
          appStore={appStore}
          settingsStore={settingsStore}
          projects={projects}
          projectId="proj-1"
          alwaysProjectScope
        />
      ));
      flush();

      // Edit A -> B and wait for save B to start.
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/b.ts" } });
      flush();
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenCalledTimes(1);

      // Edit B -> C while B is still in flight.
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/c.ts" } });
      flush();

      // Reject B; C must then save once on the next debounce window.
      rejectB(new Error("transient write failure"));
      await vi.advanceTimersByTimeAsync(450);

      expect(updateReviewSettings).toHaveBeenCalledTimes(2);
      expect(updateReviewSettings).toHaveBeenNthCalledWith(
        2,
        { review_paths: [{ tool: "write", path: "src/c.ts" }], expected_revision: "rev-1" },
        "proj-1",
      );
      expect(settingsStore.state.review?.owned_review_paths).toEqual([{ tool: "write", path: "src/c.ts" }]);

      await vi.advanceTimersByTimeAsync(900);
      expect(updateReviewSettings).toHaveBeenCalledTimes(2);
    } finally {
      vi.useRealTimers();
    }
  });

  it("does not spin or clear the conflict error when conflict reload also fails", async () => {
    vi.useFakeTimers();
    try {
      const updateReviewSettings = vi
        .fn()
        .mockRejectedValueOnce(
          new LycaonApiError("review settings changed on disk", 409, API_ERROR_CODE.SOURCE_WRITE_CONFLICT),
        )
        .mockResolvedValueOnce({
          scope: "project",
          review_paths: [{ tool: "write", path: "src/c.ts" }],
          owned_review_paths: [{ tool: "write", path: "src/c.ts" }],
          inherited_review_paths: [],
          skips: [],
          revision: "rev-3",
          merged_from: ["bundled", "project"],
        });
      const getReviewSettings = vi.fn().mockRejectedValueOnce(new Error("reload unreachable"));
      const client = stubClient({ updateReviewSettings, getReviewSettings });
      const appStore = createAppStore();
      const settingsStore = createSettingsStore();
      settingsStore.actions.setReview({
        scope: "project",
        review_paths: [{ tool: "write", path: "src/a.ts" }],
        owned_review_paths: [{ tool: "write", path: "src/a.ts" }],
        inherited_review_paths: [],
        skips: [],
        revision: "rev-1",
        merged_from: ["bundled", "project"],
      }, "proj-1");
      const projects = mockProjectsStore([
        { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
      ] as never);

      render(() => (
        <EditReviewSettingsPanel
          client={client}
          appStore={appStore}
          settingsStore={settingsStore}
          projects={projects}
          projectId="proj-1"
          alwaysProjectScope
        />
      ));
      flush();

      // Edit A -> B; write conflicts and reload fails.
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/b.ts" } });
      flush();
      await vi.advanceTimersByTimeAsync(450);

      expect(updateReviewSettings).toHaveBeenCalledTimes(1);
      expect(getReviewSettings).toHaveBeenCalledTimes(1);
      expect(settingsStore.state.error).toContain("review settings changed on disk");

      // Advance across several debounce windows: must not retry or clear error.
      await vi.advanceTimersByTimeAsync(450);
      await vi.advanceTimersByTimeAsync(450);
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenCalledTimes(1);
      expect(getReviewSettings).toHaveBeenCalledTimes(1);
      expect(settingsStore.state.error).toContain("review settings changed on disk");

      // Subsequent edit C saves once.
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/c.ts" } });
      flush();
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenCalledTimes(2);
      expect(settingsStore.state.error).toBeUndefined();
    } finally {
      vi.useRealTimers();
    }
  });

  it("adopts incoming rules after adding and removing a rule before autosave without writing back stale rules", async () => {
    vi.useFakeTimers();
    try {
      const updateReviewSettings = vi.fn();
      const client = stubClient({ updateReviewSettings });
      const appStore = createAppStore();
      const settingsStore = createSettingsStore();
      settingsStore.actions.setReview({
        scope: "project",
        review_paths: [{ tool: "write", path: "src/a.ts" }],
        owned_review_paths: [{ tool: "write", path: "src/a.ts" }],
        inherited_review_paths: [],
        skips: [],
        revision: "rev-1",
        merged_from: ["bundled", "project"],
      }, "proj-1");
      const projects = mockProjectsStore([
        { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
      ] as never);

      render(() => (
        <EditReviewSettingsPanel
          client={client}
          appStore={appStore}
          settingsStore={settingsStore}
          projects={projects}
          projectId="proj-1"
          alwaysProjectScope
        />
      ));
      flush();

      // Add a rule, then remove it again before the automatic save fires.
      fireEvent.click(screen.getByTestId("edit-review-add-rule"));
      flush();
      const removeButtons = screen.getAllByRole("button", { name: "Remove" });
      fireEvent.click(removeButtons[removeButtons.length - 1]!);
      flush();

      // Another window adds a rule and publishes the updated snapshot.
      settingsStore.actions.setReview({
        scope: "project",
        review_paths: [
          { tool: "write", path: "src/a.ts" },
          { tool: "write", path: "src/from-other-window.ts" },
        ],
        owned_review_paths: [
          { tool: "write", path: "src/a.ts" },
          { tool: "write", path: "src/from-other-window.ts" },
        ],
        inherited_review_paths: [],
        skips: [],
        revision: "rev-2",
        merged_from: ["bundled", "project"],
      }, "proj-1");
      flush();

      await vi.advanceTimersByTimeAsync(900);
      expect(updateReviewSettings).not.toHaveBeenCalled();
      expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("src/a.ts");
      expect((screen.getByTestId("edit-review-path-1") as HTMLInputElement).value).toBe("src/from-other-window.ts");
    } finally {
      vi.useRealTimers();
    }
  });

  it("saves a pending edit for the original project when switching projects within 400 ms", async () => {
    vi.useFakeTimers();
    try {
      const updateReviewSettings = vi.fn().mockResolvedValue({
        scope: "project",
        review_paths: [{ tool: "write", path: "src/updated.ts" }],
        owned_review_paths: [{ tool: "write", path: "src/updated.ts" }],
        inherited_review_paths: [],
        skips: [],
        revision: "rev-a2",
        merged_from: ["bundled", "project"],
      });
      const client = stubClient({ updateReviewSettings });
      const appStore = createAppStore();
      const settingsStore = createSettingsStore();
      settingsStore.actions.setReview({
        scope: "project",
        review_paths: [{ tool: "write", path: "src/a.ts" }],
        owned_review_paths: [{ tool: "write", path: "src/a.ts" }],
        inherited_review_paths: [],
        skips: [],
        revision: "rev-a1",
        merged_from: ["bundled", "project"],
      }, "proj-a");
      const projects = mockProjectsStore([
        { id: "proj-a", roots: [{ id: "root-a", path: "/repo-a", is_primary: true }] },
        { id: "proj-b", roots: [{ id: "root-b", path: "/repo-b", is_primary: true }] },
      ] as never);
      const [activeProjectId, setActiveProjectId] = createSignal("proj-a");

      const view = render(() => (
        <EditReviewSettingsPanel
          client={client}
          appStore={appStore}
          settingsStore={settingsStore}
          projects={projects}
          projectId={activeProjectId()}
          alwaysProjectScope
        />
      ));
      flush();

      const input = screen.getByTestId("edit-review-path-0") as HTMLInputElement;
      fireEvent.input(input, { target: { value: "src/updated.ts" } });
      flush();
      await vi.advanceTimersByTimeAsync(100);
      expect(updateReviewSettings).not.toHaveBeenCalled();

      setActiveProjectId("proj-b");
      flush();

      expect(updateReviewSettings).toHaveBeenCalledTimes(1);
      expect(updateReviewSettings).toHaveBeenCalledWith(
        {
          review_paths: [{ tool: "write", path: "src/updated.ts" }],
          expected_revision: "rev-a1",
        },
        "proj-a",
      );
      view.unmount();
    } finally {
      vi.useRealTimers();
    }
  });

  it("flushes a second edit made during an in-flight save on unmount with the revision from the first save", async () => {
    vi.useFakeTimers();
    try {
      let releaseFirstSave!: (res: ReviewSettingsResponse) => void;
      const updateReviewSettings = vi
        .fn()
        .mockImplementationOnce(
          () =>
            new Promise<ReviewSettingsResponse>((resolve) => {
              releaseFirstSave = resolve;
            }),
        )
        .mockResolvedValueOnce({
          scope: "project",
          review_paths: [{ tool: "write", path: "src/second.ts" }],
          owned_review_paths: [{ tool: "write", path: "src/second.ts" }],
          inherited_review_paths: [],
          skips: [],
          revision: "rev-3",
          merged_from: ["bundled", "project"],
        });
      const client = stubClient({ updateReviewSettings });
      const appStore = createAppStore();
      const settingsStore = createSettingsStore();
      settingsStore.actions.setReview({
        scope: "project",
        review_paths: [{ tool: "write", path: "src/initial.ts" }],
        owned_review_paths: [{ tool: "write", path: "src/initial.ts" }],
        inherited_review_paths: [],
        skips: [],
        revision: "rev-1",
        merged_from: ["bundled", "project"],
      }, "proj-1");
      const projects = mockProjectsStore([
        { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
      ] as never);

      const view = render(() => (
        <EditReviewSettingsPanel
          client={client}
          appStore={appStore}
          settingsStore={settingsStore}
          projects={projects}
          projectId="proj-1"
          alwaysProjectScope
        />
      ));
      flush();

      const input = screen.getByTestId("edit-review-path-0") as HTMLInputElement;
      fireEvent.input(input, { target: { value: "src/first.ts" } });
      flush();
      await vi.advanceTimersByTimeAsync(400);
      expect(updateReviewSettings).toHaveBeenCalledTimes(1);
      expect(updateReviewSettings).toHaveBeenNthCalledWith(
        1,
        {
          review_paths: [{ tool: "write", path: "src/first.ts" }],
          expected_revision: "rev-1",
        },
        "proj-1",
      );

      // Make a second edit while the first save is still in flight, then leave.
      fireEvent.input(input, { target: { value: "src/second.ts" } });
      flush();
      view.unmount();

      releaseFirstSave({
        scope: "project",
        review_paths: [{ tool: "write", path: "src/first.ts" }],
        owned_review_paths: [{ tool: "write", path: "src/first.ts" }],
        inherited_review_paths: [],
        skips: [],
        revision: "rev-2",
        merged_from: ["bundled", "project"],
      });
      await vi.advanceTimersByTimeAsync(0);

      expect(updateReviewSettings).toHaveBeenCalledTimes(2);
      expect(updateReviewSettings).toHaveBeenNthCalledWith(
        2,
        {
          review_paths: [{ tool: "write", path: "src/second.ts" }],
          expected_revision: "rev-2",
        },
        "proj-1",
      );
    } finally {
      vi.useRealTimers();
    }
  });

  it("stays quiet while a project is not loaded yet and adopts its rules once the project arrives", async () => {
    const updateReviewSettings = vi.fn().mockResolvedValue({
      scope: "project",
      review_paths: [{ tool: "write", path: "src/updated.ts" }],
      owned_review_paths: [{ tool: "write", path: "src/updated.ts" }],
      inherited_review_paths: [],
      skips: [],
      revision: "rev-2",
      merged_from: ["bundled", "project"],
    });
    const client = stubClient({ updateReviewSettings });
    const appStore = createAppStore();
    const settingsStore = createSettingsStore();
    const [loadedProjects, setLoadedProjects] = createSignal<Project[]>([]);
    const baseProjects = mockProjectsStore([]);
    const projects = {
      ...baseProjects,
      state: {
        ...baseProjects.state,
        get projects() {
          return loadedProjects();
        },
      },
    };

    render(() => (
      <EditReviewSettingsPanel
        client={client}
        appStore={appStore}
        settingsStore={settingsStore}
        projects={projects}
        projectId="proj-late"
        alwaysProjectScope
      />
    ));
    flush();

    expect(screen.queryByTestId("edit-review-path-0")).toBeNull();
    expect(updateReviewSettings).not.toHaveBeenCalled();

    // Now the project arrives in the store alongside its loaded project review settings.
    setLoadedProjects([wireProject("/tmp/proj-late", "proj-late")]);
    settingsStore.actions.setReview({
      scope: "project",
      review_paths: [{ tool: "write", path: "src/late.ts" }],
      owned_review_paths: [{ tool: "write", path: "src/late.ts" }],
      inherited_review_paths: [],
      skips: [],
      revision: "rev-1",
      merged_from: ["bundled", "project"],
    }, "proj-late");
    flush();

    expect((screen.getByTestId("edit-review-path-0") as HTMLInputElement).value).toBe("src/late.ts");

    fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/updated.ts" } });
    flush();
    await waitFor(() => expect(updateReviewSettings).toHaveBeenCalledTimes(1));
    expect(updateReviewSettings).toHaveBeenCalledWith(
      { review_paths: [{ tool: "write", path: "src/updated.ts" }], expected_revision: "rev-1" },
      "proj-late",
    );
  });

  it("does not overwrite a foreign rule when a newer draft exists after conflict or when a newer revision arrives while a draft waits", async () => {
    vi.useFakeTimers();
    try {
      let hostRev = "rev-1";
      let hostRules: ReviewSettingsResponse["review_paths"] = [{ tool: "write", path: "src/a.ts" }];
      let rejectFirst!: (err: Error) => void;
      const firstCall = new Promise<ReviewSettingsResponse>((_resolve, reject) => {
        rejectFirst = reject;
      });
      const updateReviewSettings = vi.fn(
        async (req: { review_paths?: ReviewSettingsResponse["review_paths"]; expected_revision?: string }) => {
          if (updateReviewSettings.mock.calls.length === 1) {
            return firstCall;
          }
          if (req.expected_revision !== hostRev) {
            throw new LycaonApiError("conflict", 409, API_ERROR_CODE.SOURCE_WRITE_CONFLICT);
          }
          hostRules = [...(req.review_paths ?? [])];
          hostRev = "rev-3";
          return {
            scope: "project" as const,
            review_paths: hostRules,
            owned_review_paths: hostRules,
            inherited_review_paths: [],
            skips: [],
            revision: hostRev,
            merged_from: ["bundled", "project"],
          };
        },
      );
      const getReviewSettings = vi.fn(async () => ({
        scope: "project" as const,
        review_paths: hostRules,
        owned_review_paths: hostRules,
        inherited_review_paths: [],
        skips: [],
        revision: hostRev,
        merged_from: ["bundled", "project"],
      }));
      const client = stubClient({ updateReviewSettings, getReviewSettings });
      const appStore = createAppStore();
      const settingsStore = createSettingsStore();
      settingsStore.actions.setReview({
        scope: "project",
        review_paths: [...hostRules],
        owned_review_paths: [...hostRules],
        inherited_review_paths: [],
        skips: [],
        revision: hostRev,
        merged_from: ["bundled", "project"],
      }, "proj-1");
      const projects = mockProjectsStore([
        { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
      ] as never);

      render(() => (
        <EditReviewSettingsPanel
          client={client}
          appStore={appStore}
          settingsStore={settingsStore}
          projects={projects}
          projectId="proj-1"
          alwaysProjectScope
        />
      ));
      flush();

      // Edit 1 starts saving at rev-1.
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/b.ts" } });
      flush();
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenCalledTimes(1);

      // Meanwhile a foreign writer adds src/foreign.ts (rev-2), and the user types src/c.ts.
      hostRules = [{ tool: "write", path: "src/a.ts" }, { tool: "write", path: "src/foreign.ts" }];
      hostRev = "rev-2";
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/c.ts" } });
      flush();

      // First save rejects with 409; panel reloads rev-2, but must NOT save the stale rev-1 draft under rev-2.
      rejectFirst(new LycaonApiError("conflict", 409, API_ERROR_CODE.SOURCE_WRITE_CONFLICT));
      await vi.advanceTimersByTimeAsync(1000);

      expect(updateReviewSettings).toHaveBeenCalledTimes(1);
      expect(hostRules).toContainEqual({ tool: "write", path: "src/foreign.ts" });

      // Even if a newer foreign revision arrives while a draft waits, nothing overwrites it.
      hostRules = [...hostRules, { tool: "write", path: "src/foreign-2.ts" }];
      hostRev = "rev-2b";
      settingsStore.actions.setReview({
        scope: "project",
        review_paths: [...hostRules],
        owned_review_paths: [...hostRules],
        inherited_review_paths: [],
        skips: [],
        revision: hostRev,
        merged_from: ["bundled", "project"],
      }, "proj-1");
      flush();
      await vi.advanceTimersByTimeAsync(1000);

      expect(updateReviewSettings).toHaveBeenCalledTimes(1);
      expect(hostRules).toContainEqual({ tool: "write", path: "src/foreign.ts" });
      expect(hostRules).toContainEqual({ tool: "write", path: "src/foreign-2.ts" });
      expect(screen.getByTestId("edit-review-changed-elsewhere")).toBeTruthy();
    } finally {
      vi.useRealTimers();
    }
  });

  it("treats empty owned_review_paths as empty without falling back to inherited review_paths, allowing add and remove of last rule", async () => {
    vi.useFakeTimers();
    try {
      const inherited = [{ tool: "write", path: "global/**" }];
      const updateReviewSettings = vi.fn(
        async (req: { review_paths?: ReviewSettingsResponse["review_paths"]; expected_revision?: string }): Promise<ReviewSettingsResponse> => ({
          scope: "project",
          review_paths: [...inherited, ...(req.review_paths ?? [])],
          owned_review_paths: [...(req.review_paths ?? [])],
          inherited_review_paths: inherited.map((rule) => ({ rule, origin: "global" as const })),
        skips: [],
          revision: req.expected_revision === "rev-empty" ? "rev-one" : "rev-empty-2",
          merged_from: ["bundled", "global", "project"],
        }),
      );
      const client = stubClient({ updateReviewSettings });
      const appStore = createAppStore();
      const settingsStore = createSettingsStore();
      settingsStore.actions.setReview({
        scope: "project",
        review_paths: inherited,
        owned_review_paths: [],
        inherited_review_paths: inherited.map((rule) => ({ rule, origin: "global" as const })),
        skips: [],
        revision: "rev-empty",
        merged_from: ["bundled", "global"],
      }, "proj-1");
      const projects = mockProjectsStore([
        { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
      ] as never);

      render(() => (
        <EditReviewSettingsPanel
          client={client}
          appStore={appStore}
          settingsStore={settingsStore}
          projects={projects}
          projectId="proj-1"
          alwaysProjectScope
        />
      ));
      flush();

      // Must NOT fall back to review_paths: zero owned editable inputs initially.
      expect(screen.queryByTestId("edit-review-path-0")).toBeNull();

      // Add one rule and let it save.
      fireEvent.click(screen.getByTestId("edit-review-add-rule"));
      flush();
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/only.ts" } });
      flush();
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenNthCalledWith(
        1,
        { review_paths: [{ tool: "", path: "src/only.ts" }], expected_revision: "rev-empty" },
        "proj-1",
      );

      // Remove the last rule and verify empty owned list saves cleanly.
      fireEvent.click(screen.getByText("Remove"));
      flush();
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenNthCalledWith(
        2,
        { review_paths: [], expected_revision: "rev-one" },
        "proj-1",
      );
      expect(screen.queryByTestId("edit-review-path-0")).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it("saves a trailing revert-to-initial edit made during an in-flight save for its own project across project switch and panel close", async () => {
    vi.useFakeTimers();
    try {
      let resolveFirst!: (res: ReviewSettingsResponse) => void;
      const firstSave = new Promise<ReviewSettingsResponse>((resolve) => {
        resolveFirst = resolve;
      });
      const updateReviewSettings = vi
        .fn()
        .mockImplementationOnce(() => firstSave)
        .mockImplementation(
          async (req: { review_paths?: ReviewSettingsResponse["review_paths"]; expected_revision?: string }): Promise<ReviewSettingsResponse> => ({
            scope: "project",
            review_paths: req.review_paths ?? [],
            owned_review_paths: req.review_paths ?? [],
            inherited_review_paths: [],
            skips: [],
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
        skips: [],
        revision: "rev-1",
        merged_from: ["bundled", "project"],
      }, "proj-1");
      const projects = mockProjectsStore([
        { id: "proj-1", roots: [{ id: "root-1", path: "/repo-1", is_primary: true }] },
        { id: "proj-2", roots: [{ id: "root-2", path: "/repo-2", is_primary: true }] },
      ] as never);
      const [activeProject, setActiveProject] = createSignal("proj-1");

      render(() => (
        <EditReviewSettingsPanel
          client={client}
          appStore={appStore}
          settingsStore={settingsStore}
          projects={projects}
          projectId={activeProject()}
          alwaysProjectScope
        />
      ));
      flush();

      // Edit A -> B and start save 1 for proj-1.
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/b.ts" } });
      flush();
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenCalledTimes(1);

      // While save 1 is in flight, revert back to initial value src/a.ts AND switch to proj-2.
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/a.ts" } });
      flush();
      setActiveProject("proj-2");
      flush();

      // Complete save 1 for proj-1 -> trailing revert to src/a.ts must save for proj-1 with rev-2.
      resolveFirst({
        scope: "project",
        review_paths: [{ tool: "write", path: "src/b.ts" }],
        owned_review_paths: [{ tool: "write", path: "src/b.ts" }],
        inherited_review_paths: [],
        skips: [],
        revision: "rev-2",
        merged_from: ["bundled", "project"],
      });
      await vi.advanceTimersByTimeAsync(50);

      expect(updateReviewSettings).toHaveBeenCalledTimes(2);
      expect(updateReviewSettings).toHaveBeenNthCalledWith(
        2,
        { review_paths: [{ tool: "write", path: "src/a.ts" }], expected_revision: "rev-2" },
        "proj-1",
      );
    } finally {
      vi.useRealTimers();
    }
  });

  it("keeps conflict refresh counted as part of the in-flight save so the next save uses the refreshed revision", async () => {
    vi.useFakeTimers();
    try {
      let releaseRefresh!: (res: ReviewSettingsResponse) => void;
      const getReviewSettings = vi.fn().mockImplementationOnce(
        () =>
          new Promise<ReviewSettingsResponse>((resolve) => {
            releaseRefresh = resolve;
          }),
      );
      const updateReviewSettings = vi
        .fn()
        .mockRejectedValueOnce(
          new LycaonApiError("conflict", 409, API_ERROR_CODE.SOURCE_WRITE_CONFLICT),
        )
        .mockResolvedValueOnce({
          scope: "project",
          review_paths: [{ tool: "write", path: "src/c.ts" }],
          owned_review_paths: [{ tool: "write", path: "src/c.ts" }],
          inherited_review_paths: [],
          skips: [],
          revision: "rev-3",
          merged_from: ["bundled", "project"],
        });
      const client = stubClient({ updateReviewSettings, getReviewSettings });
      const appStore = createAppStore();
      const settingsStore = createSettingsStore();
      settingsStore.actions.setReview({
        scope: "project",
        review_paths: [{ tool: "write", path: "src/a.ts" }],
        owned_review_paths: [{ tool: "write", path: "src/a.ts" }],
        inherited_review_paths: [],
        skips: [],
        revision: "rev-1",
        merged_from: ["bundled", "project"],
      }, "proj-1");
      const projects = mockProjectsStore([
        { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
      ] as never);

      render(() => (
        <EditReviewSettingsPanel
          client={client}
          appStore={appStore}
          settingsStore={settingsStore}
          projects={projects}
          projectId="proj-1"
          alwaysProjectScope
        />
      ));
      flush();

      // Trigger first edit -> conflicts on rev-1 and starts conflict refresh.
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/b.ts" } });
      flush();
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenCalledTimes(1);
      expect(getReviewSettings).toHaveBeenCalledTimes(1);

      // While conflict refresh is pending, autoSave must still treat the save as in-flight (no second save).
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenCalledTimes(1);

      // Conflict refresh finishes with rev-2 -> the person's rules replace rev-2 (not stale rev-1).
      releaseRefresh({
        scope: "project",
        review_paths: [{ tool: "write", path: "src/remote.ts" }],
        owned_review_paths: [{ tool: "write", path: "src/remote.ts" }],
        inherited_review_paths: [],
        skips: [],
        revision: "rev-2",
        merged_from: ["bundled", "project"],
      });
      await vi.advanceTimersByTimeAsync(50);

      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/c.ts" } });
      flush();
      await vi.advanceTimersByTimeAsync(500);
      expect(updateReviewSettings).toHaveBeenCalledTimes(1);
      fireEvent.click(screen.getByTestId("edit-review-save-mine"));
      flush();
      await vi.advanceTimersByTimeAsync(500);

      expect(updateReviewSettings).toHaveBeenCalledTimes(2);
      expect(updateReviewSettings).toHaveBeenNthCalledWith(
        2,
        { review_paths: [{ tool: "write", path: "src/c.ts" }], expected_revision: "rev-2" },
        "proj-1",
      );
    } finally {
      vi.useRealTimers();
    }
  });

  it.each([
    { choice: "edit-review-use-saved", kept: "src/foreign.ts", noticed: "refresh" },
    { choice: "edit-review-save-mine", kept: "src/mine.ts", noticed: "refresh" },
    { choice: "edit-review-use-saved", kept: "src/foreign.ts", noticed: "refused save" },
    { choice: "edit-review-save-mine", kept: "src/mine.ts", noticed: "refused save" },
  ])("says when rules changed under a draft and lets the person decide ($choice after a $noticed)", async ({ choice, kept, noticed }) => {
    vi.useFakeTimers();
    try {
      const review = (path: string, revision: string): ReviewSettingsResponse => ({
        scope: "project",
        review_paths: [{ tool: "write", path }],
        owned_review_paths: [{ tool: "write", path }],
        inherited_review_paths: [],
        skips: [],
        revision,
        merged_from: ["bundled", "project"],
      });
      let host = review("src/a.ts", "rev-1");
      const updateReviewSettings = vi.fn(
        async (req: { review_paths?: ReviewSettingsResponse["review_paths"]; expected_revision?: string }) => {
          if (req.expected_revision !== host.revision) {
            throw new LycaonApiError("conflict", 409, API_ERROR_CODE.SOURCE_WRITE_CONFLICT);
          }
          host = review(req.review_paths?.[0]?.path ?? "", `${host.revision}+`);
          return host;
        },
      );
      const settingsStore = createSettingsStore();
      settingsStore.actions.setReview(host, "proj-1");
      render(() => (
        <EditReviewSettingsPanel
          client={stubClient({ updateReviewSettings, getReviewSettings: vi.fn(async () => host) })}
          appStore={createAppStore()}
          settingsStore={settingsStore}
          projects={mockProjectsStore([
            { id: "proj-1", roots: [{ id: "root-1", path: "/repo", is_primary: true }] },
          ] as never)}
          projectId="proj-1"
          alwaysProjectScope
        />
      ));
      flush();
      const path = () => (screen.getByTestId("edit-review-path-0") as HTMLInputElement).value;
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/mine.ts" } });
      flush();
      expect(screen.queryByTestId("edit-review-changed-elsewhere")).toBeNull();

      host = review("src/foreign.ts", "rev-2");
      if (noticed === "refresh") settingsStore.actions.setReview(host, "proj-1");
      flush();
      await vi.advanceTimersByTimeAsync(1000);
      flush();
      expect(updateReviewSettings).toHaveBeenCalledTimes(noticed === "refresh" ? 0 : 1);
      expect(screen.getByTestId("edit-review-changed-elsewhere")).toBeTruthy();
      expect(path()).toBe("src/mine.ts");

      fireEvent.click(screen.getByTestId(choice));
      flush();
      await vi.advanceTimersByTimeAsync(1000);
      flush();
      expect(screen.queryByTestId("edit-review-changed-elsewhere")).toBeNull();
      expect(path()).toBe(kept);
      expect(host.owned_review_paths?.[0]?.path).toBe(kept);

      // Later edits save by themselves again.
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/next.ts" } });
      flush();
      await vi.advanceTimersByTimeAsync(1000);
      expect(host.owned_review_paths?.[0]?.path).toBe("src/next.ts");
    } finally {
      vi.useRealTimers();
    }
  });

  it.each(["opening another project", "closing the panel"])("saves an edit left by %s while another project's save is still running", async (leaving) => {
    vi.useFakeTimers();
    try {
      const review = (path: string, revision: string): ReviewSettingsResponse => ({
        scope: "project",
        review_paths: [{ tool: "write", path }],
        owned_review_paths: [{ tool: "write", path }],
        inherited_review_paths: [],
        skips: [],
        revision,
        merged_from: ["bundled", "project"],
      });
      const updateReviewSettings = vi.fn((_req: unknown, projectId?: string) =>
        projectId === "proj-a"
          ? new Promise<ReviewSettingsResponse>(() => undefined)
          : Promise.resolve(review("src/b2.ts", "rev-b2")));
      const settingsStore = createSettingsStore();
      settingsStore.actions.setReview(review("src/a.ts", "rev-a"), "proj-a");
      const [projectId, setProjectId] = createSignal("proj-a");
      const open = (id: string, path: string) => {
        setProjectId(id);
        flush();
        settingsStore.actions.setReview(review(path, `rev-${id}`), id);
        flush();
      };
      const view = render(() => (
        <EditReviewSettingsPanel
          client={stubClient({ updateReviewSettings })}
          appStore={createAppStore()}
          settingsStore={settingsStore}
          projects={mockProjectsStore(["proj-a", "proj-b", "proj-c"].map((id) => (
            { id, roots: [{ id: `root-${id}`, path: `/${id}`, is_primary: true }] })) as never)}
          projectId={projectId()}
          alwaysProjectScope
        />
      ));
      flush();
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/a2.ts" } });
      flush();
      await vi.advanceTimersByTimeAsync(450);
      expect(updateReviewSettings).toHaveBeenCalledTimes(1);

      open("proj-b", "src/b.ts");
      fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/b2.ts" } });
      flush();
      if (leaving === "closing the panel") view.unmount();
      else open("proj-c", "src/c.ts");
      await vi.advanceTimersByTimeAsync(1000);

      expect(updateReviewSettings).toHaveBeenCalledTimes(2);
      expect(updateReviewSettings).toHaveBeenLastCalledWith(
        { review_paths: [{ tool: "write", path: "src/b2.ts" }], expected_revision: "rev-proj-b" },
        "proj-b",
      );
    } finally {
      vi.useRealTimers();
    }
  });
});
