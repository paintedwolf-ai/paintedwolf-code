import { flush } from "solid-js";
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

  it("renders the empty state when hydrated and connected with no running commands", () => {
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 1,
      processes: [],
    });

    render(() => (
      <ProjectRunningView
        projectId="proj_1"
        appStore={appStore}
        onOpenSession={() => undefined}
      />
    ));

    expect(screen.getByTestId("project-running-empty").textContent).toBe(
      "Nothing running or watching",
    );
    expect(
      screen.getByTestId("activity-empty-new-standing-watch").textContent,
    ).toBe("New standing watch");
  });

  it("groups running commands by chat, updates live on start/rename/archive, and opens the owning chat", () => {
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
      listProjectWatches: vi.fn(async () => ({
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
      listProjectWatches: vi.fn(async () => ({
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
        listProjectWatches: vi.fn(async () => ({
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
        listProjectWatches: vi.fn(async () => ({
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
      revision: 1, expires_at: "2026-05-01T00:00:00Z",
      created_at: "2026-04-20T12:00:00Z", updated_at: "2026-04-20T12:00:00Z",
      standing_draft: { name: "Release review", prompt: "Review the release", replaces: standingId },
    };
    let resolveProjectWatches!: (result: Awaited<ReturnType<LycaonClient["listProjectWatches"]>>) => void;
    const listProjectWatches = vi.fn(() => new Promise<Awaited<ReturnType<LycaonClient["listProjectWatches"]>>>(
      (resolve) => { resolveProjectWatches = resolve; },
    ));
    const listWatches = vi.fn(async () => ({ watches: [watch] }));
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const client = stubClient({ listProjectWatches, listWatches, listWatchRuns: async () => ({ runs: [] }) });

    render(() => (
      <ProjectRunningView projectId={projectId} appStore={appStore} client={client}
        onOpenSession={vi.fn()} />
    ));
    await waitFor(() => expect(listProjectWatches).toHaveBeenCalledWith(projectId, { owner: "all" }));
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

    fireEvent.click(screen.getByTestId("standing-watch-editor-close"));
    await waitFor(() => expect(screen.queryByTestId("standing-watch-editor")).toBeNull());
    openRunningStage({ projectId, watchId: standingId });
    await waitFor(() => expect(screen.getByTestId<HTMLInputElement>("standing-watch-name-input").value).toBe("Nightly review"));
  });

  it("routes openRunningStage requests to the registered sink", async () => {
    const sink = vi.fn();
    openRunningStage({ projectId: "proj_1" });
    const unregister = registerOpenRunningStageSink(sink);
    expect(sink).toHaveBeenCalledWith({ projectId: "proj_1" });
    unregister();
  });
});
