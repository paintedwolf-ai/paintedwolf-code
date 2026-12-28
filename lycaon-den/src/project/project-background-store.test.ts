import { beforeEach, describe, expect, it, vi } from "vitest";
import { stubClient } from "../test/client-fixture.ts";
import type {
  BackgroundProcessStopResult,
  BackgroundProcessTerminationReason,
  ProjectBackgroundProcess,
  ProjectBackgroundProcessListResponse,
} from "../api/types.ts";
import { formatBackgroundTerminationReason } from "./background-termination-reason.ts";
import {
  applyProjectBackgroundEvent,
  applyProjectBackgroundSessionEvent,
  applyProjectBackgroundSnapshot,
  patchProjectBackgroundSession,
  projectBackgroundFor,
  resetProjectBackgroundForTests,
  resyncProjectBackground,
  retainProjectBackgroundProject,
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
});
