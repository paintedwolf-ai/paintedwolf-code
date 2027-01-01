import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createLycaonClient } from "../api/client-impl.ts";
import { stubClient } from "../test/client-fixture.ts";
import type {
  BackgroundProcessStopResult,
  BackgroundProcessTerminationReason,
  ProjectBackgroundEvent,
  ProjectBackgroundProcess,
  ProjectBackgroundProcessListResponse,
} from "../api/types.ts";
import wireFixture from "./project-background-wire-events.fixture.json";
import { formatBackgroundTerminationReason } from "./background-termination-reason.ts";
import {
  applyProjectBackgroundEvent,
  applyProjectBackgroundSessionEvent,
  applyProjectBackgroundSnapshot,
  onProjectBackgroundEvent,
  patchProjectBackgroundSession,
  projectBackgroundFor,
  resetProjectBackgroundForTests,
  resyncProjectBackground,
  retainProjectBackgroundProject,
  sessionRunningBackgroundCount,
  stopProjectBackgroundCommand,
} from "./project-background-store.ts";

function makeProcess(
  overrides: Partial<ProjectBackgroundProcess> = {},
): ProjectBackgroundProcess {
  return {
    process_id: "bg_1",
    project_id: "proj_1",
    command: "bun run dev",
    working_dir: "app",
    ports: ["127.0.0.1:5173"],
    running: true,
    started_at: "2026-04-20T12:00:00Z",
    session_id: "sess_1",
    session_title: "Frontend server",
    session_archived: false,
    ...overrides,
  };
}

describe("formatBackgroundTerminationReason", () => {
  it("maps every host termination reason to plain words and falls back to Ended", () => {
    const cases: Array<[BackgroundProcessTerminationReason, string]> = [
      ["stopped", "Stopped"],
      ["stopped_by_user", "Stopped by you"],
      ["stopped_by_agent", "Stopped by the agent"],
      ["root_detached", "Stopped when the folder was removed"],
      ["chat_deleted", "Stopped when the chat was deleted"],
      ["project_deleted", "Stopped when the project was deleted"],
      ["app_quit", "Ended when Painted Wolf Code quit"],
      ["worker_completed", "Stopped when the worker finished"],
      ["worker_canceled", "Stopped when the worker was canceled"],
      ["timed_out", "Timed out"],
      ["exited", "Exited"],
    ];
    for (const [reason, expected] of cases) {
      expect(formatBackgroundTerminationReason(reason)).toBe(expected);
    }
    expect(formatBackgroundTerminationReason(undefined)).toBe("Ended");
  });
});

describe("project-background-store", () => {
  beforeEach(() => {
    resetProjectBackgroundForTests();
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("reconciles snapshots and live events by revision watermark", () => {
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 2,
      processes: [makeProcess({ process_id: "bg_1", ports: [] })],
    });

    expect(projectBackgroundFor("proj_1").runningCount).toBe(1);
    expect(projectBackgroundFor("proj_1").hydrated).toBe(true);

    // Stale event at or below floor is ignored.
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_1",
      session_id: "sess_1",
      action: "ended",
      revision: 2,
      running: false,
      process: makeProcess({
        process_id: "bg_1",
        running: false,
        ended_at: "2026-04-20T12:01:00Z",
        termination_reason: "exited",
      }),
    });
    expect(projectBackgroundFor("proj_1").runningCount).toBe(1);

    // Newer ports_changed event updates the row.
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_1",
      session_id: "sess_1",
      action: "ports_changed",
      revision: 3,
      running: true,
      ports: ["127.0.0.1:3000", "127.0.0.1:3001"],
      process: makeProcess({
        process_id: "bg_1",
        ports: ["127.0.0.1:3000", "127.0.0.1:3001"],
      }),
    });
    expect(
      projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.ports,
    ).toEqual(["127.0.0.1:3000", "127.0.0.1:3001"]);

    // Newer ended event moves the row to recentlyEnded.
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_1",
      session_id: "sess_1",
      action: "ended",
      revision: 4,
      running: false,
      termination_reason: "stopped_by_agent",
      process: makeProcess({
        process_id: "bg_1",
        running: false,
        ports: [],
        ended_at: "2026-04-20T12:02:00Z",
        termination_reason: "stopped_by_agent",
      }),
    });
    expect(projectBackgroundFor("proj_1").runningCount).toBe(0);
    expect(projectBackgroundFor("proj_1").recentlyEnded).toHaveLength(1);
    expect(
      projectBackgroundFor("proj_1").recentlyEnded[0]?.termination_reason,
    ).toBe("stopped_by_agent");
  });

  it("keeps pending-stop state until the end event arrives, even after the stop request resolves", async () => {
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 1,
      processes: [makeProcess({ process_id: "bg_1" })],
    });

    let resolveStop!: (info: BackgroundProcessStopResult) => void;
    const client = stubClient({
      stopProjectBackgroundProcess: vi.fn(
        () =>
          new Promise<BackgroundProcessStopResult>((resolve) => {
            resolveStop = resolve;
          }),
      ),
    });

    const stopPromise = stopProjectBackgroundCommand(client, "proj_1", "bg_1");
    expect(projectBackgroundFor("proj_1").stoppingIds.has("bg_1")).toBe(true);
    expect(projectBackgroundFor("proj_1").runningCount).toBe(1);
    expect(projectBackgroundFor("proj_1").recentlyEnded).toHaveLength(0);

    // Stop HTTP request resolves while process is still exiting (running: true).
    resolveStop({
      process_id: "bg_1",
      stop_requested: true,
      running: true,
    });
    await stopPromise;

    // Must NOT move to Recently ended merely because the stop request was accepted.
    expect(projectBackgroundFor("proj_1").stoppingIds.has("bg_1")).toBe(true);
    expect(projectBackgroundFor("proj_1").runningCount).toBe(1);
    expect(projectBackgroundFor("proj_1").recentlyEnded).toHaveLength(0);

    // Host emits ended event with stopped_by_user.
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
        running: false,
        ports: [],
        ended_at: "2026-04-20T12:03:00Z",
        termination_reason: "stopped_by_user",
      }),
    });

    expect(projectBackgroundFor("proj_1").stoppingIds.has("bg_1")).toBe(false);
    expect(projectBackgroundFor("proj_1").runningCount).toBe(0);
    expect(projectBackgroundFor("proj_1").recentlyEnded).toHaveLength(1);
    expect(
      projectBackgroundFor("proj_1").recentlyEnded[0]?.termination_reason,
    ).toBe("stopped_by_user");
  });

  it("clears pending state, records the error, and allows retry when stop rejects", async () => {
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 1,
      processes: [makeProcess({ process_id: "bg_1" })],
    });

    const stopFn = vi
      .fn<() => Promise<BackgroundProcessStopResult>>()
      .mockRejectedValueOnce(new Error("Process signal denied"))
      .mockResolvedValueOnce({
        process_id: "bg_1",
        stop_requested: true,
        running: true,
      });
    const client = stubClient({
      stopProjectBackgroundProcess: stopFn,
    });

    const ok1 = await stopProjectBackgroundCommand(client, "proj_1", "bg_1");
    expect(ok1).toBe(false);
    expect(projectBackgroundFor("proj_1").stoppingIds.has("bg_1")).toBe(false);
    expect(projectBackgroundFor("proj_1").stopErrors.get("bg_1")).toBe(
      "Process signal denied",
    );

    // Retry succeeds and clears the error.
    const ok2 = await stopProjectBackgroundCommand(client, "proj_1", "bg_1");
    expect(ok2).toBe(true);
    expect(projectBackgroundFor("proj_1").stopErrors.has("bg_1")).toBe(false);
    expect(projectBackgroundFor("proj_1").stoppingIds.has("bg_1")).toBe(true);
  });

  it("discards late responses for a previous project when switching projects", async () => {
    let resolveProj1!: (res: ProjectBackgroundProcessListResponse) => void;
    const client = stubClient({
      listProjectBackgroundProcesses: vi.fn((projectId: string) => {
        if (projectId === "proj_1") {
          return new Promise<ProjectBackgroundProcessListResponse>(
            (resolve) => {
              resolveProj1 = resolve;
            },
          );
        }
        return Promise.resolve({
          revision: 1,
          processes: [
            makeProcess({
              process_id: "bg_proj_2",
              project_id: "proj_2",
              command: "cargo watch",
              session_id: "sess_2",
              session_title: "Rust chat",
            }),
          ],
        });
      }),
    });

    const p1 = resyncProjectBackground(client, "proj_1");
    retainProjectBackgroundProject("proj_2");
    await resyncProjectBackground(client, "proj_2");

    resolveProj1({
      revision: 5,
      processes: [makeProcess({ process_id: "bg_proj_1", command: "npm start" })],
    });
    await p1;

    expect(projectBackgroundFor("proj_1").hydrated).toBe(false);
    expect(projectBackgroundFor("proj_1").runningGroups).toHaveLength(0);
    expect(
      projectBackgroundFor("proj_2").runningGroups[0]?.processes[0]?.command,
    ).toBe("cargo watch");
  });

  it("updates owning chat title and archived flag live on session events and patches", () => {
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 1,
      processes: [
        makeProcess({
          process_id: "bg_1",
          session_id: "sess_1",
          session_title: "Initial title",
          session_archived: false,
        }),
      ],
    });

    patchProjectBackgroundSession("proj_1", "sess_1", {
      session_archived: true,
    });
    expect(
      projectBackgroundFor("proj_1").runningGroups[0]?.sessionArchived,
    ).toBe(true);

    applyProjectBackgroundSessionEvent({
      id: "sess_1",
      project_id: "proj_1",
      action: "updated",
      status: "idle",
      title: "Renamed chat",
      archived: false,
    });
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.sessionTitle).toBe(
      "Renamed chat",
    );
    expect(
      projectBackgroundFor("proj_1").runningGroups[0]?.sessionArchived,
    ).toBe(false);
  });

  it("updates running process liveness on liveness_changed events and clears it on ended", () => {
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 1,
      processes: [makeProcess({ process_id: "bg_live", running: true, liveness: "active" })],
    });
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_live",
      session_id: "sess_1",
      action: "liveness_changed",
      revision: 2,
      running: true,
      liveness: "unknown",
    });
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.liveness).toBe("unknown");
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_live",
      session_id: "sess_1",
      action: "ended",
      revision: 3,
      running: false,
      exit_code: 0,
    });
    expect(projectBackgroundFor("proj_1").recentlyEnded[0]?.liveness).toBeUndefined();
  });

  it("keeps floor intact and rejects stale events during and after a failed resync", async () => {
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 10,
      processes: [
        makeProcess({
          process_id: "bg_1",
          running: false,
          ended_at: "2026-04-20T12:05:00Z",
          termination_reason: "exited",
        }),
      ],
    });
    expect(projectBackgroundFor("proj_1").runningCount).toBe(0);

    let rejectResync!: (err: Error) => void;
    const client = stubClient({
      listProjectBackgroundProcesses: vi.fn(
        () =>
          new Promise<ProjectBackgroundProcessListResponse>((_, reject) => {
            rejectResync = reject;
          }),
      ),
    });

    const pending = resyncProjectBackground(client, "proj_1");

    // Stale event arriving while resync is in flight must not resurrect bg_1.
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_1",
      session_id: "sess_1",
      action: "started",
      revision: 5,
      running: true,
      process: makeProcess({ process_id: "bg_1", running: true }),
    });
    expect(projectBackgroundFor("proj_1").runningCount).toBe(0);

    rejectResync(new Error("503 unavailable"));
    await pending;
    expect(projectBackgroundFor("proj_1").error).toBe("503 unavailable");

    // Stale event arriving after resync failure must also be ignored.
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_1",
      session_id: "sess_1",
      action: "started",
      revision: 6,
      running: true,
      process: makeProcess({ process_id: "bg_1", running: true }),
    });
    expect(projectBackgroundFor("proj_1").runningCount).toBe(0);
    expect(projectBackgroundFor("proj_1").recentlyEnded).toHaveLength(1);
  });

  it("ignores older snapshots arriving in reverse order directly and via concurrent metadata refreshes", async () => {
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 10,
      processes: [makeProcess({ process_id: "bg_1", running: false })],
    });
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 5,
      processes: [makeProcess({ process_id: "bg_1", running: true })],
    });
    expect(projectBackgroundFor("proj_1").runningCount).toBe(0);

    resetProjectBackgroundForTests();
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 1,
      processes: [makeProcess({ process_id: "bg_1", running: true })],
    });

    let resolveFirst!: (res: ProjectBackgroundProcessListResponse) => void;
    let resolveSecond!: (res: ProjectBackgroundProcessListResponse) => void;
    let calls = 0;
    const client = stubClient({
      listProjectBackgroundProcesses: vi.fn(
        () =>
          new Promise<ProjectBackgroundProcessListResponse>((resolve) => {
            calls += 1;
            if (calls === 1) resolveFirst = resolve;
            else resolveSecond = resolve;
          }),
      ),
    });

    applyProjectBackgroundSessionEvent(
      { project_id: "proj_1", id: "sess_1", action: "updated", status: "idle", title: "T1" },
      client,
    );
    applyProjectBackgroundSessionEvent(
      { project_id: "proj_1", id: "sess_1", action: "updated", status: "idle", title: "T2" },
      client,
    );

    resolveSecond({
      revision: 10,
      processes: [makeProcess({ process_id: "bg_1", running: false, session_title: "T2" })],
    });
    await Promise.resolve();
    expect(projectBackgroundFor("proj_1").runningCount).toBe(0);

    resolveFirst({
      revision: 5,
      processes: [makeProcess({ process_id: "bg_1", running: true, session_title: "T1" })],
    });
    await Promise.resolve();
    expect(projectBackgroundFor("proj_1").runningCount).toBe(0);
  });

  it("preserves metadata patches and session events arriving before hydration", () => {
    patchProjectBackgroundSession("proj_1", "sess_1", {
      session_title: "Renamed before hydration",
      session_archived: true,
    });
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 3,
      processes: [
        makeProcess({
          process_id: "bg_1",
          session_id: "sess_1",
          session_title: "Stale snapshot title",
          session_archived: false,
        }),
      ],
    });
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.sessionTitle).toBe(
      "Renamed before hydration",
    );
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.sessionArchived).toBe(true);

    resetProjectBackgroundForTests();
    applyProjectBackgroundSessionEvent({
      project_id: "proj_1",
      id: "sess_1",
      action: "updated",
      status: "idle",
      title: "SSE rename before hydration",
      archived: true,
    });
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 3,
      processes: [
        makeProcess({
          process_id: "bg_1",
          session_id: "sess_1",
          session_title: "Old title",
          session_archived: false,
        }),
      ],
    });
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.sessionTitle).toBe(
      "SSE rename before hydration",
    );
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.sessionArchived).toBe(true);
  });

  it("merges disjoint partial deltas and preserves full transitions arriving before hydration", async () => {
    // Two disjoint partial deltas (ports at rev=6, liveness at rev=7) before snapshot rev=5.
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_1",
      session_id: "sess_1",
      action: "ports_changed",
      revision: 6,
      running: true,
      ports: ["127.0.0.1:4000"],
    });
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_1",
      session_id: "sess_1",
      action: "liveness_changed",
      revision: 7,
      running: true,
      liveness: "unknown",
    });

    applyProjectBackgroundSnapshot("proj_1", {
      revision: 5,
      processes: [makeProcess({ process_id: "bg_1", running: true, ports: [], liveness: "active" })],
    });

    const proc = projectBackgroundFor("proj_1").runningGroups[0]?.processes[0];
    expect(proc?.ports).toEqual(["127.0.0.1:4000"]);
    expect(proc?.liveness).toBe("unknown");

    // Pre-hydration full event rev=8 survives initial resync returning older snapshot rev=5.
    resetProjectBackgroundForTests();
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_new",
      session_id: "sess_1",
      action: "started",
      revision: 8,
      running: true,
      process: makeProcess({ process_id: "bg_new", command: "cargo test" }),
    });
    const client = stubClient({
      listProjectBackgroundProcesses: vi.fn().mockResolvedValue({
        revision: 5,
        processes: [],
      }),
    });
    await resyncProjectBackground(client, "proj_1");
    expect(projectBackgroundFor("proj_1").runningCount).toBe(1);
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.process_id).toBe("bg_new");
  });

  it("preserves legitimate reconnect epoch resets and in-flight new-epoch events with lower revisions", async () => {
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 50,
      processes: [makeProcess({ process_id: "bg_old", running: true })],
    });

    let resolveResync!: (res: ProjectBackgroundProcessListResponse) => void;
    const client = stubClient({
      listProjectBackgroundProcesses: vi.fn(
        () =>
          new Promise<ProjectBackgroundProcessListResponse>((resolve) => {
            resolveResync = resolve;
          }),
      ),
    });

    const resyncPromise = resyncProjectBackground(client, "proj_1");

    // Host restarted in new epoch: SSE event rev=2 arrives while resync is still in flight (old floor=50).
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_new",
      session_id: "sess_1",
      action: "ports_changed",
      revision: 2,
      running: true,
      ports: ["127.0.0.1:9000"],
    });
    // Must not corrupt old-epoch state before resync resolves.
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.process_id).toBe("bg_old");

    resolveResync({
      revision: 1,
      processes: [makeProcess({ process_id: "bg_new", command: "vite", ports: [], running: true })],
    });
    await resyncPromise;

    // New epoch snapshot rev=1 applied AND in-flight rev=2 ports update preserved!
    expect(projectBackgroundFor("proj_1").runningCount).toBe(1);
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.process_id).toBe("bg_new");
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.ports).toEqual([
      "127.0.0.1:9000",
    ]);

    // Disposal clears buffered state for dropped project.
    retainProjectBackgroundProject("proj_other");
    expect(projectBackgroundFor("proj_1").hydrated).toBe(false);
    expect(projectBackgroundFor("proj_1").runningCount).toBe(0);
  });

  it("arbitrates concurrent resync and metadata refresh so older resync 9 cannot overwrite newer refresh 11", async () => {
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 8,
      processes: [makeProcess({ process_id: "bg_1", running: true, session_title: "Initial" })],
    });

    let resolveResync!: (res: ProjectBackgroundProcessListResponse) => void;
    let resolveMetadata!: (res: ProjectBackgroundProcessListResponse) => void;
    let calls = 0;
    const client = stubClient({
      listProjectBackgroundProcesses: vi.fn(
        () =>
          new Promise<ProjectBackgroundProcessListResponse>((resolve) => {
            calls += 1;
            if (calls === 1) resolveResync = resolve;
            else resolveMetadata = resolve;
          }),
      ),
    });

    // 1) Resync starts at floor 8 and is held in flight.
    const resyncPromise = resyncProjectBackground(client, "proj_1");

    // 2) While resync is held, a session metadata refresh starts and returns snapshot 11.
    applyProjectBackgroundSessionEvent(
      { project_id: "proj_1", id: "sess_1", action: "updated", status: "idle", title: "Fresh 11" },
      client,
    );
    resolveMetadata({
      revision: 11,
      processes: [
        makeProcess({
          process_id: "bg_1",
          running: false,
          ended_at: "2026-04-20T12:11:00Z",
          termination_reason: "exited",
          session_title: "Fresh 11",
        }),
      ],
    });
    await Promise.resolve();
    expect(projectBackgroundFor("proj_1").runningCount).toBe(0);
    expect(projectBackgroundFor("proj_1").recentlyEnded[0]?.session_title).toBe("Fresh 11");

    // 3) Older resync returns snapshot 9 (< 11): must be discarded, NOT misclassified as a restart!
    resolveResync({
      revision: 9,
      processes: [makeProcess({ process_id: "bg_1", running: true, session_title: "Stale 9" })],
    });
    await resyncPromise;

    expect(projectBackgroundFor("proj_1").runningCount).toBe(0);
    expect(projectBackgroundFor("proj_1").loading).toBe(false);
    expect(projectBackgroundFor("proj_1").recentlyEnded[0]?.session_title).toBe("Fresh 11");
  });

  it("does not let a rejected metadata refresh advance commit arbitration and drop a held reconnect reset plus buffered events", async () => {
    // Hydrated at old-epoch rev 100 with a tracked session.
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 100,
      processes: [makeProcess({ process_id: "bg_old", session_id: "sess_1", running: true })],
    });

    let resolveResync!: (res: ProjectBackgroundProcessListResponse) => void;
    let resolveMetadata!: (res: ProjectBackgroundProcessListResponse) => void;
    let calls = 0;
    const client = stubClient({
      listProjectBackgroundProcesses: vi.fn(
        () =>
          new Promise<ProjectBackgroundProcessListResponse>((resolve) => {
            calls += 1;
            if (calls === 1) resolveResync = resolve;
            else resolveMetadata = resolve;
          }),
      ),
    });

    // 1) Reconnect resync starts and is held.
    const resyncPromise = resyncProjectBackground(client, "proj_1");

    // 2) Later metadata refresh sees restarted host rev 2 and returns first;
    //    rejected by old floor 100 so it must NOT advance lastCommittedSnapshotSeq.
    applyProjectBackgroundSessionEvent(
      { project_id: "proj_1", id: "sess_1", action: "updated", status: "idle", title: "Restarted" },
      client,
    );
    resolveMetadata({
      revision: 2,
      processes: [makeProcess({ process_id: "bg_new", session_id: "sess_1", running: true })],
    });
    await Promise.resolve();
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.process_id).toBe("bg_old");

    // 3) New-epoch live event rev 3 arrives while reconnect resync is still held.
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_new",
      session_id: "sess_1",
      action: "ports_changed",
      revision: 3,
      running: true,
      ports: ["127.0.0.1:7777"],
    });

    // 4) Held authoritative reconnect resync arrives with rev 1: must commit rev 1 AND replay buffered rev 3!
    resolveResync({
      revision: 1,
      processes: [makeProcess({ process_id: "bg_new", session_id: "sess_1", ports: [], running: true })],
    });
    await resyncPromise;

    expect(projectBackgroundFor("proj_1").runningCount).toBe(1);
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.process_id).toBe("bg_new");
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.ports).toEqual([
      "127.0.0.1:7777",
    ]);
  });

  it("retires a local session patch superseded on the host during disconnect on authoritative resync", async () => {
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 4,
      processes: [makeProcess({ process_id: "bg_1", session_title: "V1", session_archived: false })],
    });

    // Local patch recorded before disconnect.
    patchProjectBackgroundSession("proj_1", "sess_1", {
      session_title: "Local V2",
      session_archived: true,
    });
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.sessionTitle).toBe("Local V2");

    // Later authoritative resync reflects host-side rename V3 that happened during disconnect.
    const client = stubClient({
      listProjectBackgroundProcesses: vi.fn().mockResolvedValue({
        revision: 7,
        processes: [makeProcess({ process_id: "bg_1", session_title: "Host V3", session_archived: false })],
      }),
    });
    await resyncProjectBackground(client, "proj_1");

    expect(projectBackgroundFor("proj_1").runningGroups[0]?.sessionTitle).toBe("Host V3");
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.sessionArchived).toBe(false);
  });

  it("triggers a follow-up resync when the bounded in-flight resync buffer overflows", async () => {
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 1,
      processes: [makeProcess({ process_id: "bg_1", running: true })],
    });

    let resolveFirst!: (res: ProjectBackgroundProcessListResponse) => void;
    let calls = 0;
    const client = stubClient({
      listProjectBackgroundProcesses: vi.fn(() => {
        calls += 1;
        if (calls === 1) {
          return new Promise<ProjectBackgroundProcessListResponse>((resolve) => {
            resolveFirst = resolve;
          });
        }
        return Promise.resolve({
          revision: 600,
          processes: [makeProcess({ process_id: "bg_1", running: false })],
        });
      }),
    });

    const first = resyncProjectBackground(client, "proj_1");
    for (let i = 2; i <= 520; i++) {
      applyProjectBackgroundEvent({
        project_id: "proj_1",
        process_id: "bg_1",
        session_id: "sess_1",
        action: "ports_changed",
        revision: i,
        running: true,
        ports: [`127.0.0.1:${3000 + i}`],
      });
    }

    resolveFirst({
      revision: 1,
      processes: [makeProcess({ process_id: "bg_1", running: true })],
    });
    await first;
    await vi.waitFor(() => expect(calls).toBe(2));
    expect(projectBackgroundFor("proj_1").runningCount).toBe(0);
  });

  it("notifies listeners and triggers coalesced hydration on real started wire payload omitting process without refresh loops or duplicate counts", async () => {
    applyProjectBackgroundSnapshot("proj-1", {
      revision: 0,
      processes: [],
    });

    const received: ProjectBackgroundEvent[] = [];
    const detach = onProjectBackgroundEvent((ev) => received.push(ev));
    try {
      let resolveHydrate!: (res: ProjectBackgroundProcessListResponse) => void;
      const listFn = vi.fn(
        () =>
          new Promise<ProjectBackgroundProcessListResponse>((resolve) => {
            resolveHydrate = resolve;
          }),
      );
      const client = stubClient({ listProjectBackgroundProcesses: listFn });

      const started = wireFixture.started_omits_process as ProjectBackgroundEvent;
      applyProjectBackgroundEvent(started, client);

      expect(received).toHaveLength(1);
      expect(received[0]?.action).toBe("started");
      expect(sessionRunningBackgroundCount("proj-1", "sess-1", 0)).toBe(1);
      expect(listFn).toHaveBeenCalledTimes(1);

      // Duplicate delivery of the same revision must not re-notify or re-fetch.
      applyProjectBackgroundEvent(started, client);
      expect(received).toHaveLength(1);
      expect(listFn).toHaveBeenCalledTimes(1);

      // Hydrating snapshot settles the row without duplicating listener notifications.
      resolveHydrate({
        revision: 1,
        processes: [
          makeProcess({
            project_id: "proj-1",
            process_id: started.process_id,
            session_id: started.session_id,
            ports: [],
          }),
        ],
      });
      await vi.waitFor(() => expect(projectBackgroundFor("proj-1").runningCount).toBe(1));
      expect(received).toHaveLength(1);
      expect(listFn).toHaveBeenCalledTimes(1);
    } finally {
      detach();
    }
  });

  it("prevents refresh loops on failed hydration and avoids duplicate listener counts on end-before-hydrate", async () => {
    applyProjectBackgroundSnapshot("proj-1", { revision: 0, processes: [] });
    const received: ProjectBackgroundEvent[] = [];
    const detach = onProjectBackgroundEvent((ev) => received.push(ev));
    try {
      const listFn = vi.fn().mockRejectedValue(new Error("transient failure"));
      const client = stubClient({ listProjectBackgroundProcesses: listFn });

      const started = wireFixture.started_omits_process as ProjectBackgroundEvent;
      applyProjectBackgroundEvent(started, client);
      await vi.waitFor(() => expect(projectBackgroundFor("proj-1").error).toBe("transient failure"));
      expect(listFn).toHaveBeenCalledTimes(1);

      // Process ends before hydration succeeds: count drops to 0, no second refresh loop, no duplicate replay.
      applyProjectBackgroundEvent(
        {
          project_id: "proj-1",
          process_id: started.process_id,
          session_id: started.session_id,
          action: "ended",
          revision: 2,
          running: false,
          exit_code: 0,
          termination_reason: "exited",
        },
        client,
      );
      expect(sessionRunningBackgroundCount("proj-1", "sess-1", 0)).toBe(0);
      expect(received.map((e) => e.action)).toEqual(["started", "ended"]);
      expect(listFn).toHaveBeenCalledTimes(1);
    } finally {
      detach();
    }
  });

  it("clears ports when real ports_changed wire payload omits ports but preserves ports on liveness-only omission", () => {
    const withPort = wireFixture.ports_changed_with_port as ProjectBackgroundEvent;
    const removed = wireFixture.ports_changed_last_port_removed as ProjectBackgroundEvent;

    applyProjectBackgroundSnapshot("proj-1", {
      revision: 1,
      processes: [
        makeProcess({
          project_id: "proj-1",
          process_id: withPort.process_id,
          session_id: withPort.session_id,
          ports: [],
        }),
      ],
    });

    applyProjectBackgroundEvent(withPort);
    expect(projectBackgroundFor("proj-1").runningGroups[0]?.processes[0]?.ports).toEqual([
      "127.0.0.1:4321",
    ]);

    // Liveness-only event omitting ports retains existing ports.
    applyProjectBackgroundEvent({
      project_id: "proj-1",
      process_id: withPort.process_id,
      session_id: withPort.session_id,
      action: "liveness_changed",
      revision: 2.5,
      running: true,
      liveness: "unknown",
    });
    expect(projectBackgroundFor("proj-1").runningGroups[0]?.processes[0]?.ports).toEqual([
      "127.0.0.1:4321",
    ]);
    expect(projectBackgroundFor("proj-1").runningGroups[0]?.processes[0]?.liveness).toBe("unknown");

    // Last-port-removed wire event omits `ports` via Go omitempty -> clears to [].
    applyProjectBackgroundEvent(removed);
    expect(projectBackgroundFor("proj-1").runningGroups[0]?.processes[0]?.ports).toEqual([]);
  });

  it("resets equal-revision state on trusted fresh reconnect without resurrecting pre-restart rows, while preserving same-epoch events on delayed coalesced reads", async () => {
    // 1) Trusted fresh reconnect after registry restart at equal revision (floor 5, pre-restart rev 6).
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 5,
      processes: [makeProcess({ process_id: "bg_old", ports: [] })],
    });
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_old",
      session_id: "sess_1",
      action: "ports_changed",
      revision: 6,
      running: true,
      ports: ["127.0.0.1:4000"],
    });

    const reconnectClient = stubClient({
      listProjectBackgroundProcesses: vi.fn().mockResolvedValue({
        revision: 5,
        processes: [makeProcess({ process_id: "bg_new", ports: ["127.0.0.1:5000"] })],
      }),
    });
    await resyncProjectBackground(reconnectClient, "proj_1", { reconnect: true });
    expect(
      projectBackgroundFor("proj_1").runningGroups.flatMap((g) => g.processes.map((p) => p.process_id)),
    ).toEqual(["bg_new"]);

    // 2) Delayed coalesced GET begun BEFORE resync on the same client triggers one bounded
    //    fresh follow-up after the prior read retires and preserves already-applied same-epoch events.
    resetProjectBackgroundForTests();
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 5,
      processes: [makeProcess({ process_id: "bg_same", ports: [] })],
    });

    const resolves: Array<(res: Response) => void> = [];
    let fetchCalls = 0;
    vi.spyOn(globalThis, "fetch").mockImplementation(() => {
      fetchCalls += 1;
      return new Promise<Response>((resolve) => {
        resolves.push(resolve);
      });
    });
    const sharedClient = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "test-token",
    });

    // Metadata refresh begins BEFORE resync (captures snapshot at rev 5).
    applyProjectBackgroundSessionEvent(
      { id: "sess_1", project_id: "proj_1", action: "updated", status: "idle" },
      sharedClient,
    );
    expect(fetchCalls).toBe(1);

    // Newer same-epoch event rev 6 is applied before resync even starts.
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_same",
      session_id: "sess_1",
      action: "ports_changed",
      revision: 6,
      running: true,
      ports: ["127.0.0.1:9000"],
    });

    // Reconnect resync starts a fresh GET past the pre-resync read on the same client.
    const resync = resyncProjectBackground(sharedClient, "proj_1", { reconnect: true });
    expect(fetchCalls).toBe(2);

    resolves[0]?.(
      new Response(
        JSON.stringify({
          revision: 5,
          processes: [makeProcess({ process_id: "bg_same", ports: [] })],
        }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
    );

    // Fresh reconnect GET reflects rev 6.
    resolves[1]?.(
      new Response(
        JSON.stringify({
          revision: 6,
          processes: [makeProcess({ process_id: "bg_same", ports: ["127.0.0.1:9000"] })],
        }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
    );
    await resync;

    expect(projectBackgroundFor("proj_1").loading).toBe(false);
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.ports).toEqual([
      "127.0.0.1:9000",
    ]);
  });

  it("recovers from a lower-revision restart during an in-flight metadata read via one bounded fresh follow-up without stuck loading on failure", async () => {
    // 1) Real shared fetch: metadata refresh in flight at floor 50, host restarts at rev 1,
    //    intervening event rev 2 arrives during old GET, follow-up GET establishes new epoch + replays rev 2.
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 50,
      processes: [makeProcess({ process_id: "bg_old", ports: [] })],
    });

    const resolves: Array<(res: Response) => void> = [];
    let fetchCalls = 0;
    vi.spyOn(globalThis, "fetch").mockImplementation(() => {
      fetchCalls += 1;
      return new Promise<Response>((resolve) => {
        resolves.push(resolve);
      });
    });
    const client = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "test-token",
    });

    applyProjectBackgroundSessionEvent(
      { id: "sess_1", project_id: "proj_1", action: "updated", status: "idle" },
      client,
    );
    expect(fetchCalls).toBe(1);

    const reconnect = resyncProjectBackground(client, "proj_1", { reconnect: true });
    expect(fetchCalls).toBe(2);

    // Intervening new-epoch event rev 2 arrives while the prior read is still in flight.
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_new",
      session_id: "sess_1",
      action: "ports_changed",
      revision: 2,
      running: true,
      ports: ["127.0.0.1:4321"],
    });

    // Old coalesced GET resolves below floor (stale rev 40 < 50): rejected by old floor,
    // must NOT leave loading stuck and must issue ONE bounded fresh follow-up GET.
    resolves[0]?.(
      new Response(
        JSON.stringify({
          revision: 40,
          processes: [makeProcess({ process_id: "bg_old", ports: [] })],
        }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
    );
    await vi.waitFor(() => expect(fetchCalls).toBe(2));

    resolves[1]?.(
      new Response(
        JSON.stringify({
          revision: 1,
          processes: [makeProcess({ process_id: "bg_new", ports: [] })],
        }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
    );
    await reconnect;

    const view = projectBackgroundFor("proj_1");
    expect(view.loading).toBe(false);
    expect(view.error).toBeNull();
    expect(view.runningGroups.flatMap((g) => g.processes.map((p) => p.process_id))).toEqual(["bg_new"]);
    expect(view.runningGroups[0]?.processes[0]?.ports).toEqual(["127.0.0.1:4321"]);

    // 2) Follow-up failure clears loading, records error, and does not loop.
    resetProjectBackgroundForTests();
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 50,
      processes: [makeProcess({ process_id: "bg_old", ports: [] })],
    });
    const resolvers2: Array<{ resolve: (r: Response) => void; reject: (e: unknown) => void }> = [];
    let calls2 = 0;
    vi.spyOn(globalThis, "fetch").mockImplementation(() => {
      calls2 += 1;
      return new Promise<Response>((resolve, reject) => {
        resolvers2.push({ resolve, reject });
      });
    });
    const client2 = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "test-token",
    });

    applyProjectBackgroundSessionEvent(
      { id: "sess_1", project_id: "proj_1", action: "updated", status: "idle" },
      client2,
    );
    const reconnectFail = resyncProjectBackground(client2, "proj_1", { reconnect: true });
    resolvers2[0]?.resolve(
      new Response(
        JSON.stringify({ revision: 40, processes: [makeProcess({ process_id: "bg_old" })] }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
    );
    await vi.waitFor(() => expect(calls2).toBe(2));
    resolvers2[1]?.resolve(
      new Response(
        JSON.stringify({ code: "internal_error", message: "host unavailable" }),
        { status: 500, headers: { "content-type": "application/json" } },
      ),
    );
    await reconnectFail;

    expect(calls2).toBe(2);
    expect(projectBackgroundFor("proj_1").loading).toBe(false);
    expect(projectBackgroundFor("proj_1").error).toBe("host unavailable");
  });

  it("fences pre-restart buffer when a reconnect follows a normal hydration resync and preserves local patches newer than a shared GET start", async () => {
    // 1) Normal hydration resync followed by same-client reconnect must fence pre-restart rev 60.
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 50,
      processes: [makeProcess({ process_id: "bg_old", ports: [] })],
    });
    const resolves: Array<(res: Response) => void> = [];
    let fetchCalls = 0;
    vi.spyOn(globalThis, "fetch").mockImplementation(() => {
      fetchCalls += 1;
      return new Promise<Response>((resolve) => {
        resolves.push(resolve);
      });
    });
    const client = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "test-token",
    });

    const normalResync = resyncProjectBackground(client, "proj_1");
    expect(fetchCalls).toBe(1);
    // Pre-restart high-revision event arrives during the normal resync.
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_old",
      session_id: "sess_1",
      action: "ports_changed",
      revision: 60,
      running: true,
      ports: ["127.0.0.1:6000"],
    });

    // Reconnect crosses boundary on the same client and starts a fresh GET immediately.
    const reconnect = resyncProjectBackground(client, "proj_1", { reconnect: true });
    expect(fetchCalls).toBe(2);

    resolves[0]?.(
      new Response(
        JSON.stringify({ revision: 50, processes: [makeProcess({ process_id: "bg_old", ports: [] })] }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
    );

    resolves[1]?.(
      new Response(
        JSON.stringify({ revision: 5, processes: [makeProcess({ process_id: "bg_new", ports: ["127.0.0.1:5000"] })] }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
    );
    await Promise.all([normalResync, reconnect]);

    expect(
      projectBackgroundFor("proj_1").runningGroups.flatMap((g) => g.processes.map((p) => p.process_id)),
    ).toEqual(["bg_new"]);

    // 2) Second subscriber sharing an in-flight GET uses the actual request-start patchSeq,
    //    so a local session patch arriving after GET #1 started is NOT retired.
    resetProjectBackgroundForTests();
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 5,
      processes: [makeProcess({ process_id: "bg_1", session_title: "Initial", ports: [] })],
    });
    let resolveShared!: (res: Response) => void;
    let sharedCalls = 0;
    vi.spyOn(globalThis, "fetch").mockImplementation(() => {
      sharedCalls += 1;
      return new Promise<Response>((resolve) => {
        resolveShared = resolve;
      });
    });
    const sharedClient = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "test-token",
    });

    const first = resyncProjectBackground(sharedClient, "proj_1", { reconnect: true, reconnectToken: "reconn-1" });
    expect(sharedCalls).toBe(1);
    patchProjectBackgroundSession("proj_1", "sess_1", { session_title: "Newer Local Title" });
    const second = resyncProjectBackground(sharedClient, "proj_1", { reconnect: true, reconnectToken: "reconn-1" });
    expect(sharedCalls).toBe(1);

    resolveShared(
      new Response(
        JSON.stringify({
          revision: 5,
          processes: [makeProcess({ process_id: "bg_1", session_title: "Initial", ports: [] })],
        }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
    );
    await Promise.all([first, second]);

    expect(projectBackgroundFor("proj_1").runningGroups[0]?.sessionTitle).toBe("Newer Local Title");
  });

  it("applies authoritative remote title rename and removal over later process updates while keeping post-fetch session patches", async () => {
    // 1) Authoritative rename wins over stale title on a later process-only event.
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 5,
      processes: [makeProcess({ process_id: "bg_1", session_title: "Old Title", ports: [] })],
    });
    let resolveSnap!: (res: ProjectBackgroundProcessListResponse) => void;
    const client = stubClient({
      listProjectBackgroundProcesses: vi.fn(
        () => new Promise<ProjectBackgroundProcessListResponse>((resolve) => { resolveSnap = resolve; }),
      ),
    });

    const r1 = resyncProjectBackground(client, "proj_1");
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_1",
      session_id: "sess_1",
      action: "ports_changed",
      revision: 6,
      running: true,
      ports: ["127.0.0.1:8080"],
    });
    resolveSnap({
      revision: 5,
      processes: [makeProcess({ process_id: "bg_1", session_title: "Authoritative Remote Title", ports: [] })],
    });
    await r1;
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.sessionTitle).toBe(
      "Authoritative Remote Title",
    );
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.ports).toEqual([
      "127.0.0.1:8080",
    ]);

    // 2) Authoritative title removal (undefined) clears stale title on a later process-only event.
    const r2 = resyncProjectBackground(client, "proj_1");
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_1",
      session_id: "sess_1",
      action: "ports_changed",
      revision: 7,
      running: true,
      ports: ["127.0.0.1:8081"],
    });
    resolveSnap({
      revision: 6,
      processes: [makeProcess({ process_id: "bg_1", session_title: undefined, ports: [] })],
    });
    await r2;
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.sessionTitle).toBeUndefined();
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.ports).toEqual([
      "127.0.0.1:8081",
    ]);

    // 3) Supplemental positive control: live session patch arriving AFTER metadata fetch begins overrides snapshot title.
    applyProjectBackgroundSessionEvent(
      { id: "sess_1", project_id: "proj_1", action: "updated", status: "idle" },
      client,
    );
    patchProjectBackgroundSession("proj_1", "sess_1", { session_title: "Post-Fetch Live Patch" });
    resolveSnap({
      revision: 7,
      processes: [makeProcess({ process_id: "bg_1", session_title: "Older Snapshot Title", ports: ["127.0.0.1:8081"] })],
    });
    await vi.waitFor(() =>
      expect(projectBackgroundFor("proj_1").runningGroups[0]?.sessionTitle).toBe("Post-Fetch Live Patch"),
    );
  });

  it("retains buffered events and overflow across overlapping reconnects sharing one in-flight GET and fences replay across client changes", async () => {
    // 1) Shared in-flight GET on one client preserves event 2 (ports_changed).
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 50,
      processes: [makeProcess({ process_id: "bg_old" })],
    });

    let resolveShared!: (res: Response) => void;
    let fetchCount = 0;
    vi.spyOn(globalThis, "fetch").mockImplementation(() => {
      fetchCount += 1;
      return new Promise<Response>((resolve) => {
        resolveShared = resolve;
      });
    });

    const client = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "test-token",
    });

    const r1 = resyncProjectBackground(client, "proj_1", { reconnect: true, reconnectToken: "reconn-shared" });
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_new",
      session_id: "sess_1",
      action: "ports_changed",
      revision: 2,
      running: true,
      ports: ["127.0.0.1:4321"],
    });
    const r2 = resyncProjectBackground(client, "proj_1", { reconnect: true, reconnectToken: "reconn-shared" });
    expect(fetchCount).toBe(1);

    resolveShared(
      new Response(
        JSON.stringify({
          revision: 1,
          processes: [makeProcess({ process_id: "bg_new", ports: [] })],
        }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
    );
    await Promise.all([r1, r2]);
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.ports).toEqual([
      "127.0.0.1:4321",
    ]);

    // 2) Client/epoch change fences replay so old-client buffered events do not replay onto new-client snapshot.
    resetProjectBackgroundForTests();
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 50,
      processes: [makeProcess({ process_id: "bg_old" })],
    });

    let resolveFirst!: (res: ProjectBackgroundProcessListResponse) => void;
    let resolveSecond!: (res: ProjectBackgroundProcessListResponse) => void;
    const oldClient = stubClient({
      listProjectBackgroundProcesses: vi.fn(
        () => new Promise<ProjectBackgroundProcessListResponse>((resolve) => { resolveFirst = resolve; }),
      ),
    });
    const newClient = stubClient({
      listProjectBackgroundProcesses: vi.fn(
        () => new Promise<ProjectBackgroundProcessListResponse>((resolve) => { resolveSecond = resolve; }),
      ),
    });

    const oldResync = resyncProjectBackground(oldClient, "proj_1", { reconnect: true });
    // Old-client event rev 2 arrives before client switch.
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_epoch_a",
      session_id: "sess_1",
      action: "ports_changed",
      revision: 2,
      running: true,
      ports: ["127.0.0.1:9999"],
    });

    // New client starts a fresh reconnect -> fences oldClient's buffered event.
    const newResync = resyncProjectBackground(newClient, "proj_1", { reconnect: true });
    resolveFirst({
      revision: 1,
      processes: [makeProcess({ process_id: "bg_epoch_a", ports: [] })],
    });
    resolveSecond({
      revision: 1,
      processes: [makeProcess({ process_id: "bg_epoch_a", ports: ["127.0.0.1:1111"] })],
    });
    await Promise.all([oldResync, newResync]);

    expect(projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.ports).toEqual([
      "127.0.0.1:1111",
    ]);
  });

  it("starts a fresh read on reconnect when an older external read is still in flight and shares it with a second reconnect", async () => {
    const resolvers: Array<(res: Response) => void> = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(
      () => new Promise<Response>((resolve) => { resolvers.push(resolve); }),
    );
    const client = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "test-token",
    });

    const external = client.listProjectBackgroundProcesses("proj_1");
    expect(resolvers).toHaveLength(1);

    const r1 = resyncProjectBackground(client, "proj_1", { reconnect: true, reconnectToken: "conn-shared" });
    expect(resolvers).toHaveLength(2);

    const r2 = resyncProjectBackground(client, "proj_1", { reconnect: true, reconnectToken: "conn-shared" });
    expect(resolvers).toHaveLength(2);

    resolvers[1]!(
      new Response(
        JSON.stringify({
          revision: 1,
          processes: [makeProcess({ process_id: "bg_fresh", command: "fresh-cmd" })],
        }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
    );
    resolvers[0]!(
      new Response(
        JSON.stringify({
          revision: 50,
          processes: [makeProcess({ process_id: "bg_stale", command: "stale-cmd" })],
        }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
    );

    await Promise.all([external, r1, r2]);
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.process_id).toBe("bg_fresh");
  });

  it("starts a fresh read on each new reconnect interruption, shares only within the same interruption, and drops an older answer that arrives last", async () => {
    const resolvers: Array<(res: Response) => void> = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(
      () => new Promise<Response>((resolve) => { resolvers.push(resolve); }),
    );
    const client = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "test-token",
    });

    const external = client.listProjectBackgroundProcesses("proj_1");
    expect(resolvers).toHaveLength(1);

    // First reconnect bypasses the older external read.
    const r1 = resyncProjectBackground(client, "proj_1", { reconnect: true, reconnectToken: "conn-1" });
    expect(resolvers).toHaveLength(2);

    // A second caller reporting the SAME interruption shares r1's in-flight read.
    const r1Same = resyncProjectBackground(client, "proj_1", { reconnect: true, reconnectToken: "conn-1" });
    expect(resolvers).toHaveLength(2);

    // A second reconnect after a NEW interruption starts a fresh read instead of sharing r1.
    const r2 = resyncProjectBackground(client, "proj_1", { reconnect: true });
    expect(resolvers).toHaveLength(3);

    // Second reconnect answers first; older reconnect and external answers arrive last and are dropped.
    resolvers[2]!(
      new Response(
        JSON.stringify({
          revision: 1,
          processes: [makeProcess({ process_id: "bg_second_reconnect", command: "second-reconnect-cmd" })],
        }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
    );
    resolvers[1]!(
      new Response(
        JSON.stringify({
          revision: 25,
          processes: [makeProcess({ process_id: "bg_first_reconnect_stale", command: "first-reconnect-stale" })],
        }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
    );
    resolvers[0]!(
      new Response(
        JSON.stringify({
          revision: 50,
          processes: [makeProcess({ process_id: "bg_external_stale", command: "external-stale" })],
        }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
    );

    await Promise.all([external, r1, r1Same, r2]);
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.process_id).toBe(
      "bg_second_reconnect",
    );
  });

  it("reads once more when a started command without a row arrives during resync and does not loop on failure", async () => {
    let resolveInitial!: (resp: ProjectBackgroundProcessListResponse) => void;
    let calls = 0;
    const listProjectBackgroundProcesses = vi.fn(async () => {
      calls += 1;
      if (calls === 1) {
        return await new Promise<ProjectBackgroundProcessListResponse>((resolve) => {
          resolveInitial = resolve;
        });
      }
      if (calls === 2) {
        return {
          revision: 2,
          processes: [makeProcess({ process_id: "bg_started", command: "vite" })],
        };
      }
      throw new Error("follow-up failed");
    });
    const client = stubClient({ listProjectBackgroundProcesses });

    const initial = resyncProjectBackground(client, "proj_1");
    applyProjectBackgroundEvent(
      {
        project_id: "proj_1",
        process_id: "bg_started",
        session_id: "sess_1",
        action: "started",
        revision: 2,
        running: true,
      },
      client,
    );
    resolveInitial({ revision: 1, processes: [] });
    await initial;
    await Promise.resolve();
    await Promise.resolve();

    expect(listProjectBackgroundProcesses).toHaveBeenCalledTimes(2);
    expect(projectBackgroundFor("proj_1").runningGroups[0]?.processes[0]?.process_id).toBe("bg_started");

    // A second started event whose follow-up fails must not loop.
    let resolveNext!: (resp: ProjectBackgroundProcessListResponse) => void;
    listProjectBackgroundProcesses.mockImplementationOnce(
      () => new Promise<ProjectBackgroundProcessListResponse>((resolve) => { resolveNext = resolve; }),
    );
    listProjectBackgroundProcesses.mockRejectedValueOnce(new Error("offline"));
    const second = resyncProjectBackground(client, "proj_1");
    applyProjectBackgroundEvent(
      {
        project_id: "proj_1",
        process_id: "bg_failed_followup",
        session_id: "sess_1",
        action: "started",
        revision: 4,
        running: true,
      },
      client,
    );
    resolveNext({ revision: 3, processes: [] });
    await second;
    await Promise.resolve();
    await Promise.resolve();
    expect(listProjectBackgroundProcesses).toHaveBeenCalledTimes(4);
  });

  it("assigns ended_at on ended events so processes ending in reverse start order sort by end time", () => {
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 1,
      processes: [
        makeProcess({ process_id: "bg_early", started_at: "2026-01-01T00:00:01Z" }),
        makeProcess({ process_id: "bg_late", started_at: "2026-01-01T00:00:05Z" }),
      ],
    });

    // End the later-started process first, then the earlier-started process second.
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_late",
      session_id: "sess_1",
      action: "ended",
      revision: 2,
      running: false,
      exit_code: 0,
    });
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_early",
      session_id: "sess_1",
      action: "ended",
      revision: 3,
      running: false,
      exit_code: 0,
    });

    const ended = projectBackgroundFor("proj_1").recentlyEnded;
    expect(ended.map((p) => p.process_id)).toEqual(["bg_early", "bg_late"]);
    expect(ended[0]?.ended_at).toBeTruthy();
    expect(ended[1]?.ended_at).toBeTruthy();
  });

  it("clears stopping state and refreshes when stop reply reports the process is already not running", async () => {
    applyProjectBackgroundSnapshot("proj_1", {
      revision: 1,
      processes: [makeProcess({ process_id: "bg_done", running: true })],
    });
    const listProjectBackgroundProcesses = vi.fn(async () => ({
      revision: 2,
      processes: [
        makeProcess({
          process_id: "bg_done",
          running: false,
          ended_at: "2026-01-01T00:01:00Z",
          exit_code: 0,
        }),
      ],
    }));
    const client = stubClient({
      stopProjectBackgroundProcess: vi.fn(async () => ({
        process_id: "bg_done",
        stop_requested: false,
        running: false,
        exit_code: 0,
      })),
      listProjectBackgroundProcesses,
    });

    const ok = await stopProjectBackgroundCommand(client, "proj_1", "bg_done");
    expect(ok).toBe(true);
    expect(projectBackgroundFor("proj_1").stoppingIds.has("bg_done")).toBe(false);
    await Promise.resolve();
    await Promise.resolve();
    expect(listProjectBackgroundProcesses).toHaveBeenCalledTimes(1);
    expect(projectBackgroundFor("proj_1").runningCount).toBe(0);
  });

  it("does not subtract a short-lived post-baseline job from pre-hydration fallback count", () => {
    // Baseline summary says 1 job is running; a new post-baseline job starts and ends before hydration.
    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_short",
      session_id: "sess_1",
      action: "started",
      revision: 2,
      running: true,
      process: makeProcess({ process_id: "bg_short", session_id: "sess_1", running: true }),
    });
    expect(sessionRunningBackgroundCount("proj_1", "sess_1", 1)).toBe(2);

    applyProjectBackgroundEvent({
      project_id: "proj_1",
      process_id: "bg_short",
      session_id: "sess_1",
      action: "ended",
      revision: 3,
      running: false,
      exit_code: 0,
    });
    expect(sessionRunningBackgroundCount("proj_1", "sess_1", 1)).toBe(1);
  });

  it("groups full snapshots by session and filters per-session running counts", () => {
    expect(sessionRunningBackgroundCount("proj_filter", "sess_a", 7)).toBe(7);

    applyProjectBackgroundSnapshot("proj_filter", {
      revision: 1,
      processes: [
        makeProcess({ process_id: "bg_a1", project_id: "proj_filter", session_id: "sess_a", session_title: "Alpha", running: true }),
        makeProcess({ process_id: "bg_a2", project_id: "proj_filter", session_id: "sess_a", session_title: "Alpha", running: false, ended_at: "2026-04-20T12:05:00Z", termination_reason: "exited" }),
        makeProcess({ process_id: "bg_b1", project_id: "proj_filter", session_id: "sess_b", session_title: "Beta", running: true }),
      ],
    });

    const view = projectBackgroundFor("proj_filter");
    expect(view.runningCount).toBe(2);
    expect(view.runningGroups.map((g) => [g.sessionId, g.processes.map((p) => p.process_id)])).toEqual([
      ["sess_a", ["bg_a1"]],
      ["sess_b", ["bg_b1"]],
    ]);
    expect(view.recentlyEnded.map((p) => p.process_id)).toEqual(["bg_a2"]);
    expect(sessionRunningBackgroundCount("proj_filter", "sess_a", 7)).toBe(1);
    expect(sessionRunningBackgroundCount("proj_filter", "sess_b", 7)).toBe(1);
    expect(sessionRunningBackgroundCount("proj_filter", "sess_none", 7)).toBe(0);
  });
});
