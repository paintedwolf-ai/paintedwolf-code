import { LycaonApiError } from "../../api/http.ts";
import { setConfirmDestructivePresenter } from "../../platform/interaction/confirm-dialog.ts";
import { createSignal, flush } from "solid-js";
// @vitest-environment jsdom
import { viewerCalendarTimeFormat } from "../../time/calendar-time.ts";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { EMPTY_APP_STATE_V1 } from "../../../shared/app-state-types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import type { LycaonClient } from "../../api/client.ts";
import type {
  AgentWatch,
  BackgroundProcessStopResult,
  ProjectBackgroundProcess,
  StandingWatch,
} from "../../api/types.ts";
import {
  activityFocusRequest,
  openRunningStage,
  registerOpenRunningStageSink,
  resetOpenRunningForTests,
} from "../../platform/navigation/open-running.ts";
import {
  applyProjectBackgroundEvent,
  applyProjectBackgroundSessionEvent,
  applyProjectBackgroundSnapshot,
  patchProjectBackgroundSession,
  resetProjectBackgroundForTests,
} from "../../project/project-background-store.ts";
import { syncContextNavPrefsFromSnapshot } from "../../settings/editor/context-nav-prefs.ts";
import { resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
import { createAppStore } from "../../store/app-state.ts";
import {
  refreshProjectWatches,
  retainProjectWatchesProject,
  sessionWatchesFor,
  upsertStandingWatchInStore,
  removeStandingWatchFromStore,
} from "../../watches/watches-store.ts";
import { ProjectContextZone } from "../nav/ProjectContextZone.tsx";
import { ProjectRunningView } from "./ProjectRunningView.tsx";

function makeProcess(
  overrides: Partial<ProjectBackgroundProcess> = {},
): ProjectBackgroundProcess {
  return {
    process_id: "bg_1",
    project_id: "proj_1",
    command: "bun run dev",
    working_dir: "apps/web",
    ports: ["127.0.0.1:5173"],
    running: true,
    started_at: "2026-04-20T12:00:00Z",
    session_id: "sess_1",
    session_title: "Web dev server",
    session_archived: false,
    ...overrides,
  };
}

const emptyList = {
  sequence: 1, runs: [],
  daily_spend_cap_nano_usd: 0, has_unpriced_standing_watch: false, enabled_standing_total: 0, watches: [],
};
const emptyClient = stubClient({ getProjectWatchSnapshot: async () => emptyList });

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (err: Error) => void;
  const promise = new Promise<T>((done, fail) => { resolve = done; reject = fail; });
  return { promise, resolve, reject };
}

function reviewFixture() {
    const projectId = "review-project";
    const sessionId = "review-session";
    const standingId = "standing-review";
    const standing: StandingWatch = {
      watch_id: standingId, project_id: projectId, owner_person_id: "person",
      name: "Nightly review", prompt: "Review main", condition_summary: "Every hour",
      conditions: [{ kind: "timer", every_minutes: 60 }], min_gap_minutes: 15,
      target: { kind: "new_chat" }, workflow_id: "default", model_id: "mock:fast",
      run_spend_limit_nano_usd: 2_000_000_000, allow_unpriced: false, daily_run_cap: 8,
      time_zone: "UTC", state: "enabled", revision: 2,
      created_at: "2026-04-20T12:00:00Z", updated_at: "2026-04-20T12:05:00Z",
    };
    const watch: AgentWatch = {
      watch_id: "review-watch", handle: "watch-review", owner_kind: "session",
      project_id: projectId, session_id: sessionId, condition_summary: "Every hour",
      conditions: [{ kind: "timer", every_minutes: 60 }],
      delivery: "collect", repeat: true, derived: false, keepable: true, state: "live",
      revision: 1, expires_at: new Date(Date.now() + 86400000).toISOString(),
      created_at: "2026-04-20T12:00:00Z", updated_at: "2026-04-20T12:00:00Z",
      standing_draft: { name: "Release review", prompt: "Review the release", replaces: standingId },
    };
    return { projectId, sessionId, standingId, standing, watch };
}

describe("ProjectRunningView", () => {
  beforeEach(() => {
    resetProjectBackgroundForTests();
    retainProjectWatchesProject(null);
    resetOpenRunningForTests();
    resetAppStateSnapshotForTests({ ...EMPTY_APP_STATE_V1 });
    syncContextNavPrefsFromSnapshot();
  });

  it("renders a neutral loading or disconnected state before hydration without claiming no commands are running", () => {
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("disconnected");

    render(() => (
      <ProjectRunningView
        projectId="proj_1"
        appStore={appStore}
        onOpenSession={() => undefined}
      />
    ));

    expect(
      screen.getByTestId("project-running-unhydrated").textContent,
    ).toContain("Reconnecting to backend…");
    expect(screen.queryByTestId("project-running-empty")).toBeNull();
  });

  it("renders the empty state when hydrated and connected with no running commands", async () => {
    await refreshProjectWatches(emptyClient, "proj_1");
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 1,
      processes: [],
    });

    render(() => (
      <ProjectRunningView
        client={emptyClient}
        projectId="proj_1"
        appStore={appStore}
        onOpenSession={() => undefined}
      />
    ));

    expect(screen.getByTestId("project-running-empty").textContent).toBe(
      "Nothing running or watching",
    );
    expect(
      screen.getByTestId("activity-new-standing-watch").textContent,
    ).toBe("New standing watch");
  });

  it("groups running commands by chat, updates live on start/rename/archive, and opens the owning chat", async () => {
    await refreshProjectWatches(emptyClient, "proj_1");
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 1,
      processes: [],
    });
    flush();

    const onOpenSession = vi.fn();
    render(() => (
      <ProjectRunningView
        client={emptyClient}
        projectId="proj_1"
        appStore={appStore}
        onOpenSession={onOpenSession}
      />
    ));

    expect(screen.getByTestId("project-running-empty")).toBeTruthy();

    // Start a background command live without reloading.
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_1",
      session_id: "sess_1",
      action: "started",
      revision: 2,
      running: true,
      ports: ["127.0.0.1:5173"],
      process: makeProcess({
        process_id: "bg_1",
        command: "vite --port 5173",
        working_dir: "packages/ui",
        ports: ["127.0.0.1:5173"],
        started_at: "2026-04-20T12:00:00Z",
        session_id: "sess_1",
        session_title: "UI work",
      }),
    });
    flush();

    expect(screen.queryByTestId("project-running-empty")).toBeNull();
    expect(
      screen.getByTestId("project-running-group-title-sess_1").textContent,
    ).toBe("UI work");
    expect(screen.getByTestId("project-running-command-bg_1").textContent).toBe(
      "vite --port 5173",
    );
    expect(screen.getByTestId("project-running-ports-bg_1").textContent).toBe(
      "Port 127.0.0.1:5173",
    );
    expect(screen.getByTestId("project-running-workdir-bg_1").textContent).toBe(
      "packages/ui",
    );
    expect(
      screen
        .getByTestId("project-running-started-bg_1")
        .getAttribute("data-tip"),
    ).toBe(viewerCalendarTimeFormat().fullDateTime(Date.parse("2026-04-20T12:00:00Z")));

    // Archive the owning chat -> Archived indicator appears.
    patchProjectBackgroundSession("proj_1", "sess_1", {
      session_archived: true,
    });
    flush();
    expect(
      screen.getByTestId("project-running-group-archived-sess_1").textContent,
    ).toBe("Archived");

    // Rename and unarchive the chat while Running is open.
    applyProjectBackgroundSessionEvent({
      id: "sess_1",
      project_id: "proj_1",
      action: "updated",
      status: "idle",
      title: "Design system server",
      archived: false,
    });
    flush();
    expect(
      screen.getByTestId("project-running-group-title-sess_1").textContent,
    ).toBe("Design system server");
    expect(
      screen.queryByTestId("project-running-group-archived-sess_1"),
    ).toBeNull();

    // Open chat button invokes onOpenSession.
    fireEvent.click(screen.getByTestId("project-running-open-chat-bg_1"));
    flush();
    expect(onOpenSession).toHaveBeenCalledWith("sess_1");
  });

  it("stops a running command with pending state until the end event arrives, then moves it to Recently ended with Stopped by you", async () => {
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 1,
      processes: [
        makeProcess({ process_id: "bg_1", command: "npm run watch" }),
      ],
    });
    flush();

    let resolveStop!: (res: BackgroundProcessStopResult) => void;
    const client = stubClient({
      getProjectWatchSnapshot: vi.fn(async () => ({
        watches: [],
        daily_spend_cap_nano_usd: 0,
        has_unpriced_standing_watch: false,
        sequence: 1, runs: [], enabled_standing_total: 0,
      })),
      stopProjectBackgroundProcess: vi.fn(
        () =>
          new Promise<BackgroundProcessStopResult>((resolve) => {
            resolveStop = resolve;
          }),
      ),
    });

    render(() => (
      <ProjectRunningView
        projectId="proj_1"
        appStore={appStore}
        client={client}
        onOpenSession={() => undefined}
      />
    ));

    const stopBtn = screen.getByRole("button", { name: "Stop npm run watch" });
    expect(stopBtn.textContent).toBe("Stop");
    expect((stopBtn as HTMLButtonElement).disabled).toBe(false);

    fireEvent.click(stopBtn);
    flush();

    expect(client.stopProjectBackgroundProcess).toHaveBeenCalledWith(
      "proj_1",
      "bg_1",
    );
    expect(stopBtn.textContent).toBe("Stopping…");
    expect((stopBtn as HTMLButtonElement).disabled).toBe(true);
    expect(screen.queryByTestId("project-running-ended-section")).toBeNull();

    // Stop HTTP call accepts the request while process is still exiting.
    resolveStop({
      process_id: "bg_1",
      stop_requested: true,
      running: true,
    });
    await Promise.resolve();

    // Still in Running with pending state.
    expect(screen.getByTestId("project-running-row-bg_1")).toBeTruthy();
    expect(stopBtn.textContent).toBe("Stopping…");
    expect(screen.queryByTestId("project-running-ended-section")).toBeNull();

    // End event arrives from the host.
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_1",
      session_id: "sess_1",
      action: "ended",
      revision: 2,
      running: false,
      termination_reason: "stopped_by_user",
      process: makeProcess({
        process_id: "bg_1",
        command: "npm run watch",
        running: false,
        ports: [],
        ended_at: "2026-04-20T12:05:00Z",
        termination_reason: "stopped_by_user",
      }),
    });
    flush();

    await waitFor(() => {
      expect(screen.queryByTestId("project-running-row-bg_1")).toBeNull();
    });

    // Recently ended section is collapsed by default.
    const endedToggle = screen.getByTestId("project-running-ended-toggle");
    expect(endedToggle.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryByTestId("project-running-ended-list")).toBeNull();

    fireEvent.click(endedToggle);
    flush();
    expect(endedToggle.getAttribute("aria-expanded")).toBe("true");
    expect(
      screen.getByTestId("project-running-ended-reason-bg_1").textContent,
    ).toBe("Stopped by you");
  });

  it("clears pending state, surfaces the error, and allows retry when stopping fails", async () => {
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 1,
      processes: [
        makeProcess({ process_id: "bg_1", command: "python -m http.server" }),
      ],
    });
    flush();

    const stopFn = vi
      .fn<() => Promise<BackgroundProcessStopResult>>()
      .mockRejectedValueOnce(new Error("Permission denied"))
      .mockResolvedValueOnce({
        process_id: "bg_1",
        stop_requested: true,
        running: true,
      });
    const client = stubClient({
      getProjectWatchSnapshot: vi.fn(async () => ({
        watches: [],
        daily_spend_cap_nano_usd: 0,
        has_unpriced_standing_watch: false,
        sequence: 1, runs: [], enabled_standing_total: 0,
      })),
      stopProjectBackgroundProcess: stopFn,
    });

    render(() => (
      <ProjectRunningView
        projectId="proj_1"
        appStore={appStore}
        client={client}
        onOpenSession={() => undefined}
      />
    ));

    const stopBtn = screen.getByRole("button", {
      name: "Stop python -m http.server",
    });
    fireEvent.click(stopBtn);
    flush();

    await waitFor(() => {
      expect(
        screen.getByTestId("project-running-stop-error-bg_1").textContent,
      ).toBe("Permission denied");
    });
    expect(stopBtn.textContent).toBe("Stop");
    expect((stopBtn as HTMLButtonElement).disabled).toBe(false);

    // Retry clears the error and enters pending-stop state.
    fireEvent.click(stopBtn);
    flush();
    expect(stopFn).toHaveBeenCalledTimes(2);
    expect(screen.queryByTestId("project-running-stop-error-bg_1")).toBeNull();
    expect(stopBtn.textContent).toBe("Stopping…");
  });

  it("retains focused controls across updates to the same running process", () => {
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    applyProjectBackgroundSnapshot("proj_1", { revision: 1, processes: [makeProcess()] });
    flush();
    render(() => <ProjectRunningView projectId="proj_1" appStore={appStore} onOpenSession={() => undefined} />);
    const control = screen.getByTestId("project-running-open-chat-bg_1");
    control.focus();
    for (let revision = 2; revision <= 8; revision += 1) {
      const command = `watch revision ${revision}`;
      applyProjectBackgroundSnapshot("proj_1", { revision, processes: [makeProcess({ command })] });
      flush();
      expect(screen.getByTestId("project-running-command-bg_1").textContent).toBe(command);
      expect(screen.getByTestId("project-running-open-chat-bg_1")).toBe(control);
      expect(document.activeElement).toBe(control);
    }
  });

  it("shows no live command count badge on Activity and shows the attention dot only for paused, disabled, or waiting-for-owner standing watches", async () => {
    const projectId = "00000000-0000-4000-8000-000000000091";
    render(() => (
      <ProjectContextZone
        projectId={projectId}
        onOpenStage={() => undefined}
        isStageActive={(id) => id === "running"}
        isStageAvailable={() => true}
      />
    ));

    expect(screen.getByTestId("project-running-entry").textContent).toContain(
      "Activity",
    );
    expect(screen.queryByTestId("project-context-badge-running")).toBeNull();
    expect(
      screen.queryByTestId("project-context-attention-running"),
    ).toBeNull();

    applyProjectBackgroundSnapshot(projectId, {
      revision: 1,
      processes: [
        makeProcess({ process_id: "bg_1", project_id: projectId }),
        makeProcess({ process_id: "bg_2", project_id: projectId, command: "redis-server" }),
      ],
    });
    expect(screen.queryByTestId("project-context-badge-running")).toBeNull();
    expect(
      screen.queryByTestId("project-context-attention-running"),
    ).toBeNull();

    await refreshProjectWatches(
      stubClient({
        getProjectWatchSnapshot: vi.fn(async () => ({
          daily_spend_cap_nano_usd: 0,
          has_unpriced_standing_watch: false,
          sequence: 1, runs: [], enabled_standing_total: 0,
          watches: [
            {
              watch_id: "00000000-0000-4000-8000-000000000001",
              owner_kind: "person" as const,
              project_id: projectId,
              revision: 2,
              standing_watch: {
                watch_id: "00000000-0000-4000-8000-000000000001",
                project_id: projectId,
                owner_person_id: "00000000-0000-4000-8000-000000000010",
                name: "CI check",
                prompt: "Verify main",
                conditions: [{ kind: "timer" as const, every_minutes: 60 }],
                condition_summary: "Every hour",
                min_gap_minutes: 15,
                target: { kind: "new_chat" as const },
                workflow_id: "default",
                model_id: "mock:fast",
                run_spend_limit_nano_usd: 2_000_000_000,
                allow_unpriced: false,
                daily_run_cap: 8,
                time_zone: "UTC",
                state: "paused" as const,
                state_reason: "consecutive_failures" as const,
                revision: 2,
                created_at: "2026-04-20T12:00:00Z",
                updated_at: "2026-04-20T12:05:00Z",
              },
            },
          ],
        })),
      }),
      projectId,
    );
    expect(screen.getByTestId("project-context-attention-running")).toBeTruthy();

    await refreshProjectWatches(
      stubClient({
        getProjectWatchSnapshot: vi.fn(async () => ({
          daily_spend_cap_nano_usd: 16_000_000_000,
          has_unpriced_standing_watch: false,
          sequence: 1, runs: [], enabled_standing_total: 1,
          watches: [],
        })),
      }),
      projectId,
    );
    expect(
      screen.queryByTestId("project-context-attention-running"),
    ).toBeNull();
  });

  it("holds proposal review until its session watch and standing basis arrive", async () => {
    const { projectId, sessionId, standingId, standing, watch } = reviewFixture();
    let resolveProjectWatches!: (result: Awaited<ReturnType<LycaonClient["getProjectWatchSnapshot"]>>) => void;
    const getProjectWatchSnapshot = vi.fn(() => new Promise<Awaited<ReturnType<LycaonClient["getProjectWatchSnapshot"]>>>(
      (resolve) => { resolveProjectWatches = resolve; },
    ));
    const listWatches = vi.fn(async () => ({ watches: [watch] }));
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const client = stubClient({ getProjectWatchSnapshot, listWatches, listWatchRuns: async () => ({ runs: [] }) });

    render(() => (
      <ProjectRunningView projectId={projectId} appStore={appStore} client={client}
        onOpenSession={vi.fn()} />
    ));
    await waitFor(() => expect(getProjectWatchSnapshot).toHaveBeenCalledWith(projectId, { owner: "all" }));
    openRunningStage({ projectId, prefillFromWatch: { sessionId, handle: watch.handle, reviewChanges: true } });
    await waitFor(() => expect(listWatches).toHaveBeenCalledWith(sessionId));
    await waitFor(() => expect(sessionWatchesFor(sessionId).byHandle.has(watch.handle)).toBe(true));
    expect(screen.queryByTestId("standing-watch-editor")).toBeNull();

    resolveProjectWatches({
      watches: [{ watch_id: standingId, project_id: projectId, owner_kind: "person",
        revision: standing.revision, standing_watch: standing }],
      daily_spend_cap_nano_usd: 0, has_unpriced_standing_watch: false, sequence: 1, runs: [], enabled_standing_total: 1,
    });
    const input = await screen.findByTestId<HTMLInputElement>("standing-watch-name-input");
    await waitFor(() => expect(input.value).toBe("Release review"));

    fireEvent.click(screen.getByTestId("standing-watch-editor-cancel"));
    await waitFor(() => expect(screen.queryByTestId("standing-watch-editor")).toBeNull());
    openRunningStage({ projectId, watchId: standingId });
    await waitFor(() => expect(screen.getByTestId<HTMLInputElement>("standing-watch-name-input").value).toBe("Nightly review"));
  });

  it.each(["commands", "watches"])("waits for both feeds when %s settle first and keeps healthy rows on failure", async first => {
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const bg = deferred<{ revision: number; processes: ProjectBackgroundProcess[] }>();
    const watches = deferred<typeof emptyList>();
    const getProjectWatchSnapshot = vi.fn().mockReturnValueOnce(watches.promise).mockResolvedValue(emptyList);
    const listProjectBackgroundProcesses = vi.fn().mockReturnValueOnce(bg.promise)
      .mockResolvedValue({ revision: 2, processes: [] });
    const client = stubClient({ getProjectWatchSnapshot, listProjectBackgroundProcesses });
    render(() => <ProjectRunningView projectId="proj_1" appStore={appStore} client={client} onOpenSession={vi.fn()} />);
    const command = () => screen.getByRole<HTMLButtonElement>("button", { name: "New standing watch" });
    expect(command().disabled).toBe(true);
    if (first === "commands") bg.resolve({ revision: 1, processes: [makeProcess()] });
    else watches.resolve(emptyList);
    if (first === "commands") await screen.findByTestId("project-running-row-bg_1");
    else await waitFor(() => expect(command().disabled).toBe(false));
    expect(screen.queryByTestId("project-running-empty")).toBeNull();
    expect(screen.getByTestId("project-running-unhydrated")).toBeTruthy();
    if (first === "commands") watches.reject(new Error("Watch read failed"));
    else bg.reject(new Error("Commands unavailable"));
    await screen.findByTestId("project-running-error");
    expect(command().disabled).toBe(first === "commands");
    expect(screen.queryByTestId("project-running-empty")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: /Retry/ }));
    await waitFor(() => expect(screen.queryByTestId("project-running-error")).toBeNull());
    if (first === "watches") await screen.findByTestId("project-running-empty");
    else {
      expect(screen.getByTestId("project-running-row-bg_1")).toBeTruthy();
      await waitFor(() => expect(command().disabled).toBe(false));
      appStore.actions.setSidecarStatus("disconnected");
      flush();
      expect(command().disabled).toBe(true);
      expect(screen.getByTestId("project-running-reconnecting")).toBeTruthy();
      expect(screen.getByRole<HTMLButtonElement>("button", { name: "Stop bun run dev" }).disabled).toBe(true);
    }
  });

  it.each(["commands", "watches"])("consumes a session link only after its group mounts when %s settle first", async first => {
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const background = deferred<{ revision: number; processes: ProjectBackgroundProcess[] }>();
    const watches = deferred<typeof emptyList>();
    const client = stubClient({
      getProjectWatchSnapshot: () => watches.promise, listProjectBackgroundProcesses: () => background.promise,
    });
    openRunningStage({ projectId: "proj_1", sessionId: "sess_1" });
    render(() => <ProjectRunningView projectId="proj_1" appStore={appStore} client={client} onOpenSession={vi.fn()} />);
    if (first === "watches") {
      watches.resolve(emptyList);
      await waitFor(() => expect(screen.getByTestId<HTMLButtonElement>("activity-new-standing-watch").disabled).toBe(false));
      expect(activityFocusRequest()?.sessionId).toBe("sess_1");
    }
    background.resolve({ revision: 1, processes: [makeProcess()] });
    await waitFor(() => expect(document.activeElement).toBe(screen.getByTestId("project-running-group-sess_1")));
    expect(activityFocusRequest()).toBeNull();
    if (first === "commands") watches.resolve(emptyList);
    openRunningStage({ projectId: "proj_1", sessionId: "gone" });
    await screen.findByText("This activity is unavailable.");
    expect(activityFocusRequest()).toBeNull();
  });

  it("waits for session hydration, retries a missing basis and opens completed history without an editor", async () => {
    const { projectId, sessionId, standing, watch } = reviewFixture();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    applyProjectBackgroundSnapshot(projectId, { revision: 1, processes: [makeProcess({ project_id: projectId, session_id: sessionId })] });
    await refreshProjectWatches(emptyClient, projectId);
    const source = deferred<{ watches: AgentWatch[] }>();
    const getProjectWatch = vi.fn()
      .mockRejectedValueOnce(new Error("Failed"))
      .mockRejectedValueOnce(new LycaonApiError("Missing", 404, "watch_not_found"))
      .mockResolvedValueOnce({ watch_id: standing.watch_id, project_id: projectId, owner_kind: "person",
        standing_watch: { ...standing, state: "completed" } });
    const client = stubClient({ listWatches: () => source.promise, getProjectWatch, listWatchRuns: async () => ({ runs: [] }) });
    render(() => <ProjectRunningView projectId={projectId} appStore={appStore} client={client} onOpenSession={vi.fn()} />);
    openRunningStage({ projectId, prefillFromWatch: { sessionId, handle: watch.handle } });
    flush();
    expect(getProjectWatch).not.toHaveBeenCalled();
    source.resolve({ watches: [watch] });
    fireEvent.click(await screen.findByRole("button", { name: "Retry lookup" }));
    await screen.findByText("This activity is unavailable.");
    expect(screen.queryByTestId("standing-watch-editor")).toBeNull();
    openRunningStage({ projectId, watchId: standing.watch_id });
    await screen.findByTestId("standing-watch-history");
    expect(getProjectWatch).toHaveBeenCalledTimes(3);
    expect(screen.queryByTestId("standing-watch-editor")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Return to Activity" }));
    openRunningStage({ projectId, sessionId });
    await waitFor(() => expect(screen.getByTestId(`project-running-group-${sessionId}`).contains(document.activeElement)).toBe(true));
  });

  it("isolates overlapping row actions, keeps the focused row through updates and restores focus on deletion", async () => {
    const { projectId, standing, standingId } = reviewFixture();
    const other = { ...standing, watch_id: "other", name: "Other" };
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    applyProjectBackgroundSnapshot(projectId, { revision: 1, processes: [] });
    await refreshProjectWatches(emptyClient, projectId);
    upsertStandingWatchInStore(standing);
    upsertStandingWatchInStore(other);
    const first = deferred<StandingWatch>();
    const second = deferred<StandingWatch>();
    const client = stubClient({
      pauseStandingWatch: (_project: string, id: string) => id === standingId ? first.promise : second.promise,
      deleteStandingWatch: async () => undefined,
    });
    render(() => <ProjectRunningView projectId={projectId} appStore={appStore} client={client} onOpenSession={vi.fn()} />);
    const trigger = (id: string) => screen.getByTestId<HTMLButtonElement>(`standing-watch-menu-${id}-trigger`);
    const select = async (id: string, action: string) => {
      fireEvent.click(trigger(id));
      fireEvent.click(await screen.findByTestId(`standing-watch-${action}-${id}`));
    };
    const disclosure = screen.getByTestId(`standing-watch-select-${standingId}`);
    disclosure.focus();
    upsertStandingWatchInStore({ ...standing, name: "Changed", revision: standing.revision + 1 });
    flush();
    expect(disclosure.textContent).toContain("Changed");
    expect(document.activeElement).toBe(disclosure);
    await select(standingId, "pause");
    await select(other.watch_id, "pause");
    first.reject(new Error("Host refused"));
    const error = await screen.findByTestId(`standing-watch-row-error-${standingId}`);
    expect(trigger(standingId).disabled).toBe(false);
    expect(trigger(other.watch_id).disabled).toBe(true);
    second.resolve({ ...other, state: "paused", revision: other.revision + 1 });
    await waitFor(() => expect(trigger(other.watch_id).disabled).toBe(false));
    expect(error.isConnected).toBe(true);
    await select(other.watch_id, "delete");
    await waitFor(() => expect(document.activeElement).toBe(disclosure));
    await select(standingId, "delete");
    await waitFor(() => expect(document.activeElement).toBe(screen.getByTestId("activity-new-standing-watch")));
  });

  it("keeps a dirty revision through refresh, disconnection, host conflict and confirmed reload", async () => {
    const { projectId, standing, standingId } = reviewFixture();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    applyProjectBackgroundSnapshot(projectId, { revision: 1, processes: [] });
    await refreshProjectWatches(emptyClient, projectId);
    upsertStandingWatchInStore(standing);
    const next = { ...standing, revision: 3, name: "Updated" };
    const updateStandingWatch = vi.fn().mockRejectedValueOnce(new LycaonApiError("Stale", 409, "watch_revision_conflict"));
    const client = stubClient({
      updateStandingWatch, listWatchRuns: async () => ({ runs: [] }),
      getProjectWatchSnapshot: async () => ({ ...emptyList, watches: [{
        watch_id: standingId, project_id: projectId, owner_kind: "person", revision: next.revision, standing_watch: next,
      }] }),
    });
    const onBack = vi.fn();
    render(() => <ProjectRunningView projectId={projectId} appStore={appStore}
      back={{ label: "Back to chat", onBack }} client={client} onOpenSession={vi.fn()} />);
    const history = () => screen.getByTestId(`standing-watch-select-${standingId}`);
    fireEvent.click(history());
    await screen.findByTestId("standing-watch-history");
    expect(screen.queryByTestId("standing-watch-editor")).toBeNull();
    fireEvent.click(await screen.findByTestId(`standing-watch-edit-${standingId}`));
    const name = await screen.findByTestId<HTMLInputElement>("standing-watch-name-input");
    expect(document.activeElement).toBe(name);
    expect(screen.queryByTestId("activity-new-standing-watch")).toBeNull();
    expect(screen.queryByTestId("standing-watches-list")).toBeNull();
    const prompt = screen.getByTestId<HTMLTextAreaElement>("standing-watch-prompt-input");
    fireEvent.input(prompt, { target: { value: "draft\nline 2" } });
    flush();
    const confirm = vi.fn().mockResolvedValueOnce(false).mockResolvedValueOnce(true);
    const stop = setConfirmDestructivePresenter(confirm);
    try {
      fireEvent.click(screen.getByRole("button", { name: "Back to chat" }));
      await waitFor(() => expect(confirm).toHaveBeenCalledTimes(1));
      upsertStandingWatchInStore(next);
      appStore.actions.setSidecarStatus("disconnected");
      flush();
      const form = screen.getByTestId("standing-watch-editor");
      fireEvent.submit(form);
      expect(updateStandingWatch).not.toHaveBeenCalled();
      appStore.actions.setSidecarStatus("connected");
      flush();
      expect(prompt.value).toBe("draft\nline 2");
      expect(name.value).toBe(standing.name);
      expect(onBack).not.toHaveBeenCalled();
      expect(updateStandingWatch).not.toHaveBeenCalled();
      fireEvent.submit(form);
      await screen.findByTestId("standing-watch-editor-error");
      expect(updateStandingWatch).toHaveBeenCalledWith(projectId, standingId, expect.objectContaining({ revision: 2 }));
      expect(prompt.value).toBe("draft\nline 2");
      const reload = await screen.findByRole<HTMLButtonElement>("button", { name: "Reload latest" });
      await waitFor(() => expect(reload.disabled).toBe(false));
      fireEvent.click(reload);
      await waitFor(() => expect(screen.getByTestId<HTMLInputElement>("standing-watch-name-input").value).toBe(next.name));
      removeStandingWatchFromStore(projectId, standingId);
      flush();
      expect(screen.getByTestId<HTMLButtonElement>("standing-watch-editor-save").disabled).toBe(true);
      fireEvent.click(screen.getByTestId("standing-watch-editor-cancel"));
      await screen.findByTestId("project-running-empty");
    } finally { stop(); }
  });

  it("retires a deferred save and its queued link when the stage is forced to another project", async () => {
    const { projectId, standing } = reviewFixture();
    const [project, switchProject] = createSignal(projectId);
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const response = deferred<StandingWatch>();
    const createStandingWatch = vi.fn(() => response.promise);
    const client = stubClient({ createStandingWatch, getProjectWatchSnapshot: async () => emptyList,
      listProjectBackgroundProcesses: async () => ({ revision: 1, processes: [] }) });
    const sink = vi.fn();
    const unregister = registerOpenRunningStageSink(sink);
    render(() => <ProjectRunningView projectId={project()} appStore={appStore} client={client} onOpenSession={vi.fn()} />);
    const begin = async (name: string) => {
      await screen.findByTestId("project-running-empty");
      fireEvent.click(screen.getByTestId("activity-new-standing-watch"));
      fireEvent.input(await screen.findByTestId("standing-watch-name-input"), { target: { value: name } });
      fireEvent.input(screen.getByTestId("standing-watch-prompt-input"), { target: { value: "Check" } });
      flush();
    };
    await begin("First");
    const form = screen.getByTestId("standing-watch-editor");
    fireEvent.submit(form);
    fireEvent.submit(form);
    openRunningStage({ projectId: "third", createNew: true });
    expect(createStandingWatch).toHaveBeenCalledOnce();
    expect(sink).not.toHaveBeenCalledWith(expect.objectContaining({ projectId: "third" }));
    switchProject("second");
    flush();
    await begin("Second");
    response.resolve(standing);
    await response.promise;
    await Promise.resolve();
    flush();
    expect(screen.getByTestId<HTMLInputElement>("standing-watch-name-input").value).toBe("Second");
    expect(sink).not.toHaveBeenCalledWith(expect.objectContaining({ projectId: "third" }));
    unregister();
  });

  it("routes openRunningStage requests to the registered sink", async () => {
    const sink = vi.fn();
    openRunningStage({ projectId: "proj_1" });
    const unregister = registerOpenRunningStageSink(sink);
    expect(sink).toHaveBeenCalledWith({ projectId: "proj_1" });
    unregister();
  });
});
