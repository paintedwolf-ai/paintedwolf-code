import {
  describe,
  expect,
  it,
} from "vitest";

import {
  createAppStore,
  INITIAL_APP_STATE,
} from "./app-state.ts";

describe("createAppStore", () => {

  it("setLLMCallStatus tracks llm turn activity chrome", () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-1",
      id: "sess-1",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "00000000-0000-4000-8000-000000000001",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "busy",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    store.actions.setLLMCallStatus({
      call_id: "c1",
      session_id: "sess-1",
      provider: "mock",
      model: "mock",
      status: "active",
      tokens: {},
    });
    // provider is kept: the composer names who a live call is waiting on.
    expect(store.state.sessionActivity["sess-1"]?.llmTurn).toEqual({
      callId: "c1",
      status: "active",
      provider: "mock",
      retry: undefined,
      guarded: false,
      provisionalHidden: false,
    });
    store.actions.setLLMCallStatus({
      call_id: "c1",
      session_id: "sess-1",
      provider: "mock",
      model: "mock",
      status: "ok",
      tokens: {},
    });
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.status).toBe("done");
    store.actions.clearLlmTurn("sess-1");
    expect(store.state.sessionActivity["sess-1"]?.llmTurn).toBeUndefined();
  });

  it("setLLMCallStatus marks guarded turns from coordinator_loop", () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-1",
      id: "sess-1",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "00000000-0000-4000-8000-000000000001",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "busy",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    store.actions.setLLMCallStatus({
      call_id: "c1",
      session_id: "sess-1",
      provider: "mock",
      model: "mock",
      status: "active",
      tokens: {},
      coordinator_loop: { host_turn: true, surface: "implement_synthesis", guarded: true },
    });
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.guarded).toBe(true);
  });

  it("mergeSession idle with title clears activity chrome", () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-1",
      id: "sess-1",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "00000000-0000-4000-8000-000000000001",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "busy",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    store.actions.setLLMCallStatus({
      status: "active",
      session_id: "sess-1",
      call_id: "c1",
      provider: "openai",
      model: "gpt-4o",
      tokens: { prompt: 1, completion: 0 },
      coordinator_loop: { host_turn: false, iteration: 1, max_iterations: 8 },
    });
    store.actions.mergeSession({
      id: "sess-1",
      status: "idle",
      title: "Chess game",
    });
    expect(store.state.currentSession?.status).toBe("idle");
    expect(store.state.currentSession?.title).toBe("Chess game");
    expect(store.state.sessionActivity["sess-1"]).toBeUndefined();
    expect(store.state.coordinatorLoopProgress).toBeUndefined();
  });

  it("a submitted prompt stays in flight until an event after its admission applies", () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-1",
      id: "sess-1",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "00000000-0000-4000-8000-000000000001",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    const held = () => store.state.sessionActivity["sess-1"]?.promptSubmissions;
    store.actions.holdPromptSubmission("sess-1", "submission-1");
    store.actions.holdPromptSubmission("sess-1", "submission-1");
    expect(held()).toEqual([{ id: "submission-1" }]);

    // Before admission answers, no event reflects the prompt.
    store.actions.releasePromptSubmissionsThrough("sess-1", 100);
    store.actions.mergeSession({ id: "sess-1", status: "idle" });
    expect(held()).toEqual([{ id: "submission-1" }]);

    store.actions.admitPromptSubmission("sess-1", "submission-1", 10, 4);
    expect(held()).toEqual([{ id: "submission-1", revision: 10 }]);
    // Revision 10 was minted, not published; events up to it predate admission.
    store.actions.releasePromptSubmissionsThrough("sess-1", 10);
    expect(held()).toEqual([{ id: "submission-1", revision: 10 }]);
    store.actions.releasePromptSubmissionsThrough("sess-1", 11);
    expect(store.state.sessionActivity["sess-1"]).toBeUndefined();
  });

  it("admission ends a hold at once when a later event already applied", () => {
    const store = createAppStore();
    store.actions.holdPromptSubmission("sess-1", "passed");
    store.actions.admitPromptSubmission("sess-1", "passed", 10, 11);
    expect(store.state.sessionActivity["sess-1"]).toBeUndefined();

    // A host that publishes no session events has nothing later to wait for.
    store.actions.holdPromptSubmission("sess-1", "unpublished");
    store.actions.admitPromptSubmission("sess-1", "unpublished", 0, undefined);
    expect(store.state.sessionActivity["sess-1"]).toBeUndefined();

    // Admission for a prompt this client no longer holds changes nothing.
    store.actions.admitPromptSubmission("sess-1", "released", 10, undefined);
    expect(store.state.sessionActivity["sess-1"]).toBeUndefined();
  });

  it("a prompt request releases only the submission it held", () => {
    const store = createAppStore();
    store.actions.holdPromptSubmission("sess-1", "submission-1");
    store.actions.holdPromptSubmission("sess-1", "submission-2");
    store.actions.admitPromptSubmission("sess-1", "submission-2", 5, undefined);
    store.actions.releasePromptSubmission("sess-1", "submission-1");
    expect(store.state.sessionActivity["sess-1"]?.promptSubmissions).toEqual([{ id: "submission-2", revision: 5 }]);
    store.actions.releasePromptSubmission("sess-1", "submission-2");
    expect(store.state.sessionActivity["sess-1"]).toBeUndefined();
  });

  it("mergeSession carries the host's prompt_pending, reading an omitted value as false", () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-1",
      id: "sess-1",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "00000000-0000-4000-8000-000000000001",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    store.actions.mergeSession({ id: "sess-1", status: "idle", prompt_pending: true });
    expect(store.state.currentSession?.prompt_pending).toBe(true);
    store.actions.mergeSession({ id: "sess-1", status: "busy" });
    expect(store.state.currentSession?.prompt_pending).toBe(false);
  });

  it("setLLMCallStatus tracks the turn on the event's own session", () => {
    const store = createAppStore();
    store.actions.setLLMCallStatus({
      call_id: "c1",
      session_id: "sess-1",
      provider: "mock",
      model: "mock",
      status: "active",
      tokens: {},
    });
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.status).toBe(
      "active",
    );
    store.actions.setLLMCallStatus({
      call_id: "c1",
      session_id: "sess-1",
      provider: "mock",
      model: "mock",
      status: "ok",
      tokens: {},
    });
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.status).toBe("done");
  });

  it("setLLMCallStatus from a background session leaves foreground chrome alone", () => {
    const store = createAppStore({
      ...INITIAL_APP_STATE,
      currentSession: {
        mode: "agent" as const,
        started: true,
        root_session_id: "sess-1",
        id: "sess-1",
        owner_person_id: "00000000-0000-4000-8000-000000000002",
        project_id: "00000000-0000-4000-8000-000000000001",
        status: "idle",
        posture: "build",
        workspace_path: "/p",
        created_at: "t",
        activity_at: "t",
        updated_at: "t",
      },
    });
    // Background turns leave the foreground loop and context rings unchanged.
    store.actions.setLLMCallStatus({
      call_id: "c1",
      session_id: "sess-2",
      provider: "mock",
      model: "mock",
      status: "active",
      tokens: { prompt: 42 },
      coordinator_loop: { host_turn: true, iteration: 3, max_iterations: 30 },
    });

    expect(store.state.sessionActivity["sess-2"]?.llmTurn?.status).toBe("active");
    expect(store.state.sessionActivity["sess-1"]).toBeUndefined();
    expect(store.state.coordinatorLoopProgress).toBeUndefined();
    expect(store.state.contextUsage).toBeUndefined();
  });

  it("setLLMCallStatus ok keeps coordinator loop progress until session idle", () => {
    const store = createAppStore({
      ...INITIAL_APP_STATE,
      currentSession: {
        mode: "agent" as const,
        started: true,
        root_session_id: "sess-1",
        id: "sess-1",
        owner_person_id: "00000000-0000-4000-8000-000000000002",
        project_id: "00000000-0000-4000-8000-000000000001",
        status: "busy",
        posture: "build",
        workspace_path: "/p",
        created_at: "t",
        activity_at: "t",
        updated_at: "t",
      },
    });
    store.actions.setLLMCallStatus({
      call_id: "c1",
      session_id: "sess-1",
      provider: "mock",
      model: "mock",
      status: "active",
      tokens: {},
      coordinator_loop: {
        host_turn: true,
        iteration: 3,
        max_iterations: 30,
        surface: "implement_overlay_promote",
      },
    });
    store.actions.setLLMCallStatus({
      call_id: "c1",
      session_id: "sess-1",
      provider: "mock",
      model: "mock",
      status: "ok",
      tokens: {},
      coordinator_loop: {
        host_turn: true,
        iteration: 3,
        max_iterations: 30,
        surface: "implement_overlay_promote",
      },
    });
    expect(store.state.coordinatorLoopProgress?.surface).toBe(
      "implement_overlay_promote",
    );
    store.actions.mergeSession({ id: "sess-1", status: "idle" });
    expect(store.state.coordinatorLoopProgress).toBeUndefined();
  });

  it("setActivity keeps active leases until their matching terminal edge", () => {
    const store = createAppStore();
    const active = {
      activity_id: "activity-1",
      session_id: "sess-1",
      kind: "running_tool" as const,
      status: "active" as const,
      started_at: "2026-01-01T00:00:00Z",
      tool_name: "verify",
      tool_call_id: "call-1",
    };
    store.actions.setActivity(active);
    expect(
      store.state.sessionActivity["sess-1"]?.activities?.["activity-1"],
    ).toEqual(active);

    store.actions.setActivity({ ...active, status: "done" });
    expect(store.state.sessionActivity["sess-1"]).toBeUndefined();
  });

  it("setActivity rejects reordered active edges after done, stale steps, and reconnect regressions", () => {
    const store = createAppStore();
    const makeBootstrap = (sessionId: string, activities: import("../api/types.ts").ActivityEvent[]): import("../api/types.ts").SessionBootstrap => ({
      event_cursor: "",
      session: {
        id: sessionId,
        project_id: "proj-1",
        mode: "agent",
        started: true,
        root_session_id: sessionId,
        owner_person_id: "person-1",
        status: "busy",
        posture: "build",
        workspace_path: "/p",
        created_at: "t",
        activity_at: "t",
        updated_at: "t",
      },
      transcript: { messages: [], watermark: 0, turn_clocks: {}, turn_loads: {} },
      progress: { steps: [], revision: 0 },
      turn_clock: { session_id: sessionId, active_ms: 0, work_ms: 0, running: false },
      findings: { findings: [], revision: 0 },
      queue: { queue_items: [], hold: false, sending: false, revision: 0 },
      coordinator: {},
      background_outputs: [],
      previews: [],
      workers: [],
      checkpoints: [],
      activities,
    });
    const step2 = {
      activity_id: "cred-1",
      session_id: "sess-1",
      kind: "indexing_credentials" as const,
      status: "active" as const,
      started_at: "2026-12-14T22:00:00Z",
      role: "coordinator" as const,
      indexing: {
        root_id: "r1",
        root_label: "web_app",
        directories_visited: 30,
        credential_files_read: 2,
        step_sequence: 2,
        cumulative_directories_visited: 120,
        cumulative_credential_files_read: 5,
      },
    };
    store.actions.setActivity(step2);

    // Stale step_sequence=1 must be rejected.
    store.actions.setActivity({
      ...step2,
      indexing: {
        ...step2.indexing,
        step_sequence: 1,
        directories_visited: 10,
        cumulative_directories_visited: 10,
      },
    });
    expect(store.state.sessionActivity["sess-1"]?.activities?.["cred-1"]?.indexing?.step_sequence).toBe(2);
    expect(store.state.sessionActivity["sess-1"]?.activities?.["cred-1"]?.indexing?.cumulative_directories_visited).toBe(120);

    // Reconnect bootstrap with older cumulative count must not regress monotonic counters.
    store.actions.installSessionBootstrap(makeBootstrap("sess-1", [
      {
        ...step2,
        indexing: {
          ...step2.indexing,
          step_sequence: 3,
          directories_visited: 4,
          cumulative_directories_visited: 40,
          cumulative_credential_files_read: 1,
        },
      },
    ]));
    const afterReconnect = store.state.sessionActivity["sess-1"]?.activities?.["cred-1"]?.indexing;
    expect(afterReconnect?.step_sequence).toBe(3);
    expect(afterReconnect?.cumulative_directories_visited).toBe(120);
    expect(afterReconnect?.cumulative_credential_files_read).toBe(5);

    // Reordered active edge after done must not resurrect the closed lease.
    store.actions.setActivity({ ...step2, status: "done" });
    expect(store.state.sessionActivity["sess-1"]).toBeUndefined();
    store.actions.setActivity(step2);
    expect(store.state.sessionActivity["sess-1"]).toBeUndefined();

    // Delayed bootstrap snapshot containing the already-closed activity_id must NOT resurrect it.
    store.actions.installSessionBootstrap(makeBootstrap("sess-1", [step2]));
    expect(store.state.sessionActivity["sess-1"]?.activities).toBeUndefined();

    // A later legitimate lease on the SAME root_id (replacement or host restart)
    // gets a fresh activity_id and starts cleanly at step_sequence=1 without
    // inheriting the old lifetime's high-water counts or being rejected as stale.
    const replacedRootLease = {
      ...step2,
      activity_id: "cred-2-replacement",
      indexing: {
        root_id: "r1",
        root_label: "web_app",
        directories_visited: 2,
        credential_files_read: 0,
        step_sequence: 1,
        cumulative_directories_visited: 2,
        cumulative_credential_files_read: 0,
      },
    };
    store.actions.setActivity(replacedRootLease);
    const liveReplacement = store.state.sessionActivity["sess-1"]?.activities?.["cred-2-replacement"]?.indexing;
    expect(liveReplacement?.step_sequence).toBe(1);
    expect(liveReplacement?.cumulative_directories_visited).toBe(2);
    expect(liveReplacement?.directories_visited).toBe(2);

    // Subsequent legitimate update on the new lifetime advances normally.
    store.actions.setActivity({
      ...replacedRootLease,
      indexing: {
        ...replacedRootLease.indexing,
        directories_visited: 5,
        cumulative_directories_visited: 5,
      },
    });
    expect(store.state.sessionActivity["sess-1"]?.activities?.["cred-2-replacement"]?.indexing?.directories_visited).toBe(5);
  });

  it("closed activity history rolls over incrementally without emptying on duplicate terminal or 257th close", () => {
    const store = createAppStore();
    const makeLease = (id: string) => ({
      activity_id: id,
      session_id: "sess-roll",
      kind: "preparing_context" as const,
      status: "active" as const,
      started_at: "2026-12-14T22:00:00Z",
    });

    for (let i = 1; i <= 256; i++) {
      const lease = makeLease(`lease-${i}`);
      store.actions.setActivity(lease);
      store.actions.setActivity({ ...lease, status: "done" });
    }

    const lease256 = makeLease("lease-256");
    // Duplicate terminal at capacity must NOT clear closed history.
    store.actions.setActivity({ ...lease256, status: "done" });
    store.actions.setActivity(lease256);
    expect(store.state.sessionActivity["sess-roll"]).toBeUndefined();

    // Closing lease-257 evicts only lease-1, keeping lease-256 protected from delayed active/bootstrap.
    const lease257 = makeLease("lease-257");
    store.actions.setActivity(lease257);
    store.actions.setActivity({ ...lease257, status: "done" });
    store.actions.setActivity(lease256);
    expect(store.state.sessionActivity["sess-roll"]).toBeUndefined();

    store.actions.installSessionBootstrap({
      event_cursor: "",
      session: {
        id: "sess-roll",
        project_id: "proj-1",
        mode: "agent",
        started: true,
        root_session_id: "sess-roll",
        owner_person_id: "person-1",
        status: "busy",
        posture: "build",
        workspace_path: "/p",
        created_at: "t",
        activity_at: "t",
        updated_at: "t",
      },
      transcript: { messages: [], watermark: 0, turn_clocks: {}, turn_loads: {} },
      progress: { steps: [], revision: 0 },
      turn_clock: { session_id: "sess-roll", active_ms: 0, work_ms: 0, running: false },
      findings: { findings: [], revision: 0 },
      queue: { queue_items: [], hold: false, sending: false, revision: 0 },
      coordinator: {},
      background_outputs: [],
      previews: [],
      activities: [lease256],
      workers: [],
      checkpoints: [],
    });
    expect(store.state.sessionActivity["sess-roll"]?.activities).toBeUndefined();
  });

  it("mergeSession idle clears llm and turn activity flags", () => {
    const store = createAppStore({
      ...INITIAL_APP_STATE,
      currentSession: {
        mode: "agent" as const,
        started: true,
        root_session_id: "sess-1",
        id: "sess-1",
        owner_person_id: "00000000-0000-4000-8000-000000000002",
        project_id: "00000000-0000-4000-8000-000000000001",
        status: "busy",
        posture: "build",
        workspace_path: "/p",
        created_at: "t",
        activity_at: "t",
        updated_at: "t",
      },
      coordinatorLoopProgress: {
        host_turn: true,
        iteration: 15,
        max_iterations: 15,
        surface: "implement_overlay_promote",
      },
      sessionActivity: { "sess-1": { llmTurn: { status: "active" } } },
    });
    store.actions.mergeSession({ id: "sess-1", status: "idle" });
    expect(store.state.currentSession?.status).toBe("idle");
    expect(store.state.coordinatorLoopProgress).toBeUndefined();
    expect(store.state.sessionActivity["sess-1"]).toBeUndefined();
  });

  it("mergeSession idle preserves the stop-flight latch until HTTP settles", () => {
    const store = createAppStore({
      ...INITIAL_APP_STATE,
      currentSession: {
        mode: "agent" as const,
        started: true,
        root_session_id: "sess-1",
        id: "sess-1",
        owner_person_id: "00000000-0000-4000-8000-000000000002",
        project_id: "00000000-0000-4000-8000-000000000001",
        status: "busy",
        posture: "build",
        workspace_path: "/p",
        created_at: "t",
        activity_at: "t",
        updated_at: "t",
      },
      sessionActivity: {
        "sess-1": {
          stopping: true,
          llmTurn: { status: "active" },
        },
      },
    });
    store.actions.mergeSession({ id: "sess-1", status: "idle" });
    expect(store.state.sessionActivity["sess-1"]).toEqual({ stopping: true });
  });
});
