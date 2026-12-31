import { projectTrustView, resetProjectTrustForTests } from "../../settings/security/project-trust.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ProjectTrust, TrustFileChange } from "../../api/types.ts";
import {
  registerOpenSourceProjectLookup,
  registerOpenSourceSink,
  resetOpenSourceForTests,
} from "../../platform/navigation/open-source.ts";
import { ProjectTrustPanel } from "./ProjectTrustPanel.tsx";
import { ResidentPresenceProvider } from "../../ui/resident-presence-context.tsx";
import { invalidateSourceQueries } from "../../files/source/source-invalidation.ts";
import { SOURCE_REFRESH_IDLE_MS } from "../../files/source/source-refresh.ts";

function suggestionTrust(projectEnabled = true): ProjectTrust {
  return {
    project_id: "project-1",
    unread_count: 0,
    review: { id: "review", project_id: "project-1", changes: [] },

    surfaces: [
      {
        id: "extension_suggestions",
        label: "Suggested extensions",
        group: "suggestion",
        count: 1,
        items: [
          {
            name: "acme/reviewed",
            root_id: "root-1",
            path: ".paintedwolf/extensions.yaml",
          },
        ],
        device_enabled: true,
        project_enabled: projectEnabled,
        applying: projectEnabled,
        seen: true,
      },
    ],
  };
}

function instructionsTrust(seen = true): ProjectTrust {
  return {
    project_id: "project-1",
    unread_count: seen ? 0 : 3,
    review: { id: "review", project_id: "project-1", changes: [] },

    surfaces: [
      {
        id: "agents_md",
        label: "Instructions",
        group: "steering",
        count: 3,
        items: [
          {
            name: "AGENTS.md",
            root_id: "root-1",
            path: "AGENTS.md",
            lines: 12,
          },
          {
            name: "backend/AGENTS.md",
            root_id: "root-1",
            path: "backend/AGENTS.md",
            lines: 8,
          },
          {
            name: ".paintedwolf/AGENTS.md",
            root_id: "root-1",
            path: ".paintedwolf/AGENTS.md",
            lines: 4,
          },
        ],
        device_enabled: true,
        project_enabled: true,
        applying: true,
        seen,
      },
    ],
  };
}

beforeEach(resetProjectTrustForTests);

afterEach(() => {
  resetOpenSourceForTests();
  vi.useRealTimers();
});

describe("ProjectTrustPanel", () => {
  it("retains the opening comparison when a source refresh arrives during capture and accepts a later revision", async () => {
    vi.useFakeTimers();
    const initialChange: TrustFileChange = {
      id: "chg-a",
      root_id: "root-1",
      root_label: "Workspace",
      path: "AGENTS.md",
      surface_ids: ["agents_md"],
      kind: "modified",
      before: "v1",
      after: "v2",
    };
    const laterChange: TrustFileChange = {
      id: "chg-b",
      root_id: "root-1",
      root_label: "Workspace",
      path: ".paintedwolf/extensions.yaml",
      surface_ids: ["extension_suggestions"],
      kind: "added",
      before: "",
      after: "ext: 1",
    };
    const capturedReview: ProjectTrust = {
      ...suggestionTrust(),
      review: { id: "review-a", project_id: "project-1", changes: [initialChange] },
    };
    const refreshedRetainingReview: ProjectTrust = {
      ...instructionsTrust(true),
      review: { id: "review-a", project_id: "project-1", changes: [initialChange] },
    };
    const laterRevision: ProjectTrust = {
      ...instructionsTrust(false),
      unread_count: 2,
      review: { id: "review-b", project_id: "project-1", changes: [initialChange, laterChange] },
    };
    let finishOpening!: (review: ProjectTrust) => void;
    let finishFirstRefresh!: (review: ProjectTrust) => void;
    const openProjectTrustReview = vi.fn(() => new Promise<ProjectTrust>(resolve => { finishOpening = resolve; }));
    const getProjectTrust = vi.fn<() => Promise<ProjectTrust>>()
      .mockImplementationOnce(() => new Promise<ProjectTrust>(resolve => { finishFirstRefresh = resolve; }))
      .mockResolvedValueOnce(laterRevision);
    render(() => <ProjectTrustPanel client={stubClient({ openProjectTrustReview, getProjectTrust })}
      projectId="project-1" projectRoots={[]} />);
    invalidateSourceQueries({ projectId: "project-1" });
    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    expect(getProjectTrust).not.toHaveBeenCalled();

    // Opening review must be independently visible BEFORE the deferred GET returns.
    finishOpening(capturedReview);
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.getByTestId("project-trust-open-review").textContent).toContain("1 file change");
    expect(projectTrustView("project-1").value?.review.id).toBe("review-a");
    expect(projectTrustView("project-1").value?.review.changes).toEqual([initialChange]);
    expect(getProjectTrust).toHaveBeenCalledExactlyOnceWith("project-1");
    expect(openProjectTrustReview).toHaveBeenCalledTimes(1);

    // Release the held first GET and verify retained review, then accept genuinely changed laterRevision.
    finishFirstRefresh(refreshedRetainingReview);
    await vi.advanceTimersByTimeAsync(0);
    expect(projectTrustView("project-1").value?.review.id).toBe("review-a");
    expect(screen.getByTestId("project-trust-open-review").textContent).toContain("1 file change");

    invalidateSourceQueries({ projectId: "project-1" });
    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    expect(projectTrustView("project-1").value?.review.id).toBe("review-b");
    expect(projectTrustView("project-1").value?.review.changes).toEqual([initialChange, laterChange]);
    expect(screen.getByTestId("project-trust-open-review").textContent).toContain("2 file changes");
  });

  it("reloads retained views on return and reads source changes without marking them seen", async () => {
    vi.useFakeTimers();
    const openProjectTrustReview = vi.fn(async () => suggestionTrust());
    const changed = instructionsTrust(false);
    const getProjectTrust = vi.fn(async () => changed);
    const [active, setActive] = createSignal(false);
    const { unmount } = render(() => (
      <ResidentPresenceProvider presence={active() ? "active" : "idle"}>
        <ProjectTrustPanel client={stubClient({ openProjectTrustReview, getProjectTrust })}
          projectId="project-1" projectRoots={[]} />
      </ResidentPresenceProvider>
    ));
    invalidateSourceQueries({ projectId: "project-1" });
    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    expect(openProjectTrustReview).not.toHaveBeenCalled();
    expect(getProjectTrust).not.toHaveBeenCalled();

    setActive(true);
    flush();
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.getByTestId("project-trust-suggestions")).toBeTruthy();
    expect(openProjectTrustReview).toHaveBeenCalledExactlyOnceWith("project-1");
    invalidateSourceQueries({ projectId: "other-project" });
    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    expect(getProjectTrust).not.toHaveBeenCalled();
    for (let i = 0; i < 5; i++) invalidateSourceQueries({ projectId: "project-1" });
    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    expect(getProjectTrust).toHaveBeenCalledExactlyOnceWith("project-1");
    expect(screen.getByTestId("project-trust-steering-row-agents_md")).toBeTruthy();
    expect(openProjectTrustReview).toHaveBeenCalledTimes(1);

    setActive(false);
    flush();
    invalidateSourceQueries({ projectId: "project-1" });
    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    expect(getProjectTrust).toHaveBeenCalledTimes(1);
    setActive(true);
    flush();
    await vi.advanceTimersByTimeAsync(0);
    expect(openProjectTrustReview).toHaveBeenCalledTimes(2);
    expect(screen.getByTestId("project-trust-suggestions")).toBeTruthy();
    invalidateSourceQueries({ projectId: "project-1" });
    unmount();
    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    invalidateSourceQueries({ projectId: "project-1" });
    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    expect(getProjectTrust).toHaveBeenCalledTimes(1);
  });

  it("defers background reads until a pending trust save completes", async () => {
    vi.useFakeTimers();
    let finishSave: ((trust: ProjectTrust) => void) | undefined;
    const updateProjectTrust = vi.fn((_id: string, request: { enabled?: unknown }) =>
      request.enabled
        ? new Promise<ProjectTrust>((resolve) => { finishSave = resolve; })
        : Promise.resolve(suggestionTrust()));
    const getProjectTrust = vi.fn(async () => suggestionTrust(false));
    render(() => <ProjectTrustPanel client={stubClient({ updateProjectTrust, getProjectTrust, openProjectTrustReview: vi.fn(async () => suggestionTrust()) })}
      projectId="project-1" projectRoots={[]} />);
    await vi.advanceTimersByTimeAsync(0);
    const toggle = screen.getByTestId("project-trust-suggestions-toggle-extension_suggestions");
    fireEvent.click(toggle);
    flush();
    expect(toggle.hasAttribute("disabled")).toBe(true);
    invalidateSourceQueries({ projectId: "project-1" });
    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    expect(getProjectTrust).not.toHaveBeenCalled();
    finishSave?.(suggestionTrust(false));
    await vi.advanceTimersByTimeAsync(0);
    expect(getProjectTrust).toHaveBeenCalledExactlyOnceWith("project-1");
    expect(screen.getByTestId("project-trust-suggestions-toggle-extension_suggestions").hasAttribute("disabled")).toBe(false);
    expect(updateProjectTrust).toHaveBeenCalledTimes(1);
  });

  it("shows and switches extension suggestions when they are the only content", async () => {
    const updateProjectTrust = vi.fn(async (_projectId: string, request: unknown) => {
      const enabled = (request as { enabled?: Record<string, boolean> }).enabled;
      return suggestionTrust(enabled?.extension_suggestions ?? true);
    });
    const client = stubClient({
      updateProjectTrust,
      openProjectTrustReview: vi.fn(async () => suggestionTrust()),
    });

    render(() => (
      <ProjectTrustPanel client={client} projectId="project-1" projectRoots={[]} />
    ));

    await waitFor(() => {
      expect(screen.getByTestId("project-trust-suggestions")).toBeTruthy();
    });
    expect(screen.queryByTestId("project-trust-empty")).toBeNull();

    const toggle = screen.getByTestId("project-trust-suggestions-toggle-extension_suggestions");
    fireEvent.click(toggle);
    flush();
    await waitFor(() => {
      expect(updateProjectTrust).toHaveBeenCalledWith("project-1", {
        enabled: { extension_suggestions: false },
      });
    });
  });

  it("opens every AGENTS.md from Instructions detail in Files", async () => {
    const client = stubClient({
      openProjectTrustReview: vi.fn(async () => instructionsTrust()),
    });
    const opened = vi.fn();
    registerOpenSourceProjectLookup(() => ({
      roots: [{ id: "root-1", path: "/workspace/project", is_primary: true }],
    }));
    registerOpenSourceSink(opened);

    render(() => (
      <ProjectTrustPanel
        client={client}
        projectId="project-1"
        projectRoots={[{ id: "root-1", label: "project" }]}
      />
    ));

    const row = await screen.findByTestId("project-trust-steering-row-agents_md");
    expect(row.tagName).toBe("BUTTON");
    fireEvent.click(row);
    flush();

    await screen.findByTestId("project-trust-detail-group-agents_md");
    expect(screen.getAllByText("AGENTS.md")).toHaveLength(3);
    expect(document.querySelector('[data-trust-folder="backend"]')).toBeTruthy();
    expect(document.querySelector('[data-trust-folder=".paintedwolf"]')).toBeTruthy();

    fireEvent.click(screen.getByTestId("project-trust-detail-item-agents_md-1"));
    flush();
    await waitFor(() => {
      expect(opened).toHaveBeenCalledWith(
        expect.objectContaining({
          projectId: "project-1",
          rootId: "root-1",
          path: "backend/AGENTS.md",
          intent: "permanent",
        }),
      );
    });
  });

  it("drops a save that lands after the project changed", async () => {
    const projectATrust: ProjectTrust = {
      ...instructionsTrust(),
      project_id: "project-a",
    };
    const projectBTrust: ProjectTrust = {
      project_id: "project-b",
      unread_count: 0,
    review: { id: "review", project_id: "project-1", changes: [] },

      surfaces: [
        {
          id: "extension_suggestions",
          label: "Suggested extensions",
          group: "suggestion",
          count: 1,
          items: [
            { name: "b/only", root_id: "root-b", path: ".paintedwolf/extensions.yaml" },
          ],
          device_enabled: true,
          project_enabled: true,
          applying: true,
          seen: true,
        },
      ],
    };

    let releaseSave: (() => void) | undefined;
    const updateProjectTrust = vi.fn(
      async (projectId: string, request: { enabled?: Record<string, boolean> }) => {
        if (!request.enabled) {
          return projectId === "project-a" ? projectATrust : projectBTrust;
        }
        await new Promise<void>((resolve) => {
          releaseSave = resolve;
        });
        return projectATrust;
      },
    );
    const client = stubClient({ updateProjectTrust, openProjectTrustReview: vi.fn(async (id: string) => id === "project-a" ? projectATrust : projectBTrust) });
    const [projectId, setProjectId] = createSignal("project-a");

    render(() => (
      <ProjectTrustPanel
        client={client}
        projectId={projectId()}
        projectRoots={[]}
      />
    ));

    await screen.findByTestId("project-trust-steering-row-agents_md", undefined, { timeout: 1000 });
    const toggle = screen.getByTestId("project-trust-steering-toggle-agents_md");
    await waitFor(() => expect(toggle).toHaveProperty("disabled", false), { timeout: 1000 });
    fireEvent.click(toggle);
    flush();
    await waitFor(() => expect(releaseSave).toBeDefined(), { timeout: 1000 });

    setProjectId("project-b");
    flush();
    await screen.findByTestId("project-trust-suggestions", undefined, { timeout: 1000 });

    releaseSave?.();
    await updateProjectTrust.mock.results[0]?.value;
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(screen.queryByTestId("project-trust-steering-row-agents_md")).toBeNull();
    expect(screen.getByTestId("project-trust-suggestions")).toBeTruthy();
  });

  it("disables sibling surface switches while a save is pending and surfaces save failures", async () => {
    const combined: ProjectTrust = {
      project_id: "project-1",
      unread_count: 0,
      review: { id: "review-combined", project_id: "project-1", changes: [] },
      surfaces: [...instructionsTrust().surfaces, ...suggestionTrust().surfaces],
    };
    let rejectSave!: (error: Error) => void;
    const updateProjectTrust = vi.fn(() => new Promise<ProjectTrust>((_resolve, reject) => {
      rejectSave = reject;
    }));
    const client = stubClient({
      openProjectTrustReview: vi.fn(async () => combined),
      updateProjectTrust,
    });

    render(() => <ProjectTrustPanel client={client} projectId="project-1" projectRoots={[]} />);
    const toggleA = (await screen.findByTestId("project-trust-steering-toggle-agents_md")) as HTMLInputElement;
    const toggleB = (await screen.findByTestId("project-trust-suggestions-toggle-extension_suggestions")) as HTMLInputElement;

    fireEvent.click(toggleA);
    flush();
    expect(toggleA.disabled).toBe(true);
    expect(toggleB.disabled).toBe(true);

    // Clicking disabled sibling does not start a second concurrent request.
    fireEvent.click(toggleB);
    flush();
    expect(updateProjectTrust).toHaveBeenCalledTimes(1);

    rejectSave(new Error("save rejected"));
    await waitFor(() => expect(screen.getByTestId("project-trust-error").textContent).toBe("save rejected"));
    await Promise.resolve();
    await Promise.resolve();
    // After draining the rejection and queue turn, disabled sibling click still never enqueued a second save.
    expect(updateProjectTrust).toHaveBeenCalledTimes(1);
    expect((screen.getByTestId("project-trust-steering-toggle-agents_md") as HTMLInputElement).disabled).toBe(false);
    expect((screen.getByTestId("project-trust-suggestions-toggle-extension_suggestions") as HTMLInputElement).disabled).toBe(false);

    // Fresh enabled retry on sibling now dispatches with exact surface ID and value.
    updateProjectTrust.mockResolvedValueOnce(combined);
    fireEvent.click(screen.getByTestId("project-trust-suggestions-toggle-extension_suggestions"));
    await waitFor(() => expect(updateProjectTrust).toHaveBeenCalledTimes(2));
    expect(updateProjectTrust).toHaveBeenNthCalledWith(2, "project-1", {
      enabled: { extension_suggestions: false },
    });
    await waitFor(() => expect(screen.queryByTestId("project-trust-error")).toBeNull());
  });

  it("preserves save failure across deferred source refresh (both refresh success and secondary read failure) and clears on retry or scope change", async () => {
    vi.useFakeTimers();
    const initial = suggestionTrust(true);
    const authoritativeAfterRefresh = suggestionTrust(false);
    let rejectSave!: (error: Error) => void;
    let resolveDeferredGet!: (value: ProjectTrust) => void;
    let rejectSecondaryGet!: (error: Error) => void;
    const updateProjectTrust = vi.fn()
      .mockImplementationOnce(() => new Promise<ProjectTrust>((_resolve, reject) => { rejectSave = reject; }))
      .mockImplementationOnce(() => new Promise<ProjectTrust>((_resolve, reject) => { rejectSave = reject; }))
      .mockResolvedValueOnce(suggestionTrust(true));
    const getProjectTrust = vi.fn<() => Promise<ProjectTrust>>()
      .mockImplementationOnce(() => new Promise<ProjectTrust>(resolve => { resolveDeferredGet = resolve; }))
      .mockImplementationOnce(() => new Promise<ProjectTrust>((_resolve, reject) => { rejectSecondaryGet = reject; }));
    const client = stubClient({
      openProjectTrustReview: vi.fn(async () => initial),
      updateProjectTrust,
      getProjectTrust,
    });

    const [pid, setPid] = createSignal("project-1");
    render(() => <ProjectTrustPanel client={client} projectId={pid()} projectRoots={[]} />);
    await vi.advanceTimersByTimeAsync(0);
    const toggle = screen.getByTestId("project-trust-suggestions-toggle-extension_suggestions") as HTMLInputElement;
    expect(toggle.checked).toBe(true);

    // 1) Start save, fire source invalidation while save is pending, then reject save.
    fireEvent.click(toggle);
    flush();
    invalidateSourceQueries({ projectId: "project-1" });
    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    expect(getProjectTrust).not.toHaveBeenCalled();

    rejectSave(new Error("primary save failed"));
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.getByTestId("project-trust-error").textContent).toBe("primary save failed");
    expect(getProjectTrust).toHaveBeenCalledTimes(1);

    // Deferred GET succeeds with authoritative checked=false: save error MUST remain visible.
    resolveDeferredGet(authoritativeAfterRefresh);
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.getByTestId("project-trust-error").textContent).toBe("primary save failed");
    expect((screen.getByTestId("project-trust-suggestions-toggle-extension_suggestions") as HTMLInputElement).checked).toBe(false);

    // 2) Secondary read failure during deferred refresh MUST NOT mask the original save failure.
    fireEvent.click(screen.getByTestId("project-trust-suggestions-toggle-extension_suggestions"));
    flush();
    invalidateSourceQueries({ projectId: "project-1" });
    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    rejectSave(new Error("second save failed"));
    await vi.advanceTimersByTimeAsync(0);
    expect(getProjectTrust).toHaveBeenCalledTimes(2);
    rejectSecondaryGet(new Error("transient refresh error"));
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.getByTestId("project-trust-error").textContent).toBe("second save failed");

    // 3) Valid retry clears the error.
    fireEvent.click(screen.getByTestId("project-trust-suggestions-toggle-extension_suggestions"));
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.queryByTestId("project-trust-error")).toBeNull();

    // 4) Project change resets error cleanly.
    flush(() => setPid("project-2"));
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.queryByTestId("project-trust-error")).toBeNull();
  });

  it("keeps a failed save reported through a later source refresh, but drops a load error once a refresh succeeds", async () => {
    vi.useFakeTimers();
    const getProjectTrust = vi.fn(async () => suggestionTrust());
    const updateProjectTrust = vi.fn().mockRejectedValue(new Error("save refused"));
    const client = stubClient({
      getProjectTrust,
      updateProjectTrust,
      openProjectTrustReview: vi.fn(async () => suggestionTrust()),
    });
    render(() => <ProjectTrustPanel client={client} projectId="project-1" projectRoots={[]} />);
    const panelText = () => screen.getByTestId("project-trust-panel").textContent;
    const refresh = async () => {
      const reads = getProjectTrust.mock.calls.length;
      invalidateSourceQueries({ projectId: "project-1" });
      await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS * 20);
      expect(getProjectTrust.mock.calls.length).toBeGreaterThan(reads);
      flush();
    };
    await vi.advanceTimersByTimeAsync(0);
    flush();

    getProjectTrust.mockRejectedValueOnce(new Error("load refused"));
    await refresh();
    expect(panelText()).toContain("load refused");
    await refresh();
    expect(panelText()).not.toContain("load refused");

    fireEvent.click(screen.getByTestId("project-trust-suggestions-toggle-extension_suggestions"));
    await vi.advanceTimersByTimeAsync(0);
    flush();
    expect(panelText()).toContain("save refused");
    await refresh();
    expect(panelText()).toContain("save refused");
  });
});
