import { describe, expect, it } from "vitest";
import { createAppStore } from "./app-state.ts";
import { resolveThinkingActivityLabel } from "../chat/session/thinking-activity-label.ts";
import { applySessionTranscriptSnapshot } from "../chat/session/session-transcript-hydrate.ts";
import { applyMessageEvent } from "../chat/transcript/projection/message-events.ts";
import { stubClient } from "../test/client-fixture.ts";
import type { LLMCallEvent, Session, SessionBootstrap } from "../api/types.ts";

function makeSession(id: string, status: Session["status"] = "busy"): Session {
  return {
    id,
    root_session_id: id,
    project_id: "proj-1",
    owner_person_id: "00000000-0000-4000-8000-000000000002",
    mode: "agent",
    started: true,
    posture: "build",
    status,
    created_at: "2026-12-13T05:00:00Z",
    updated_at: "2026-12-13T05:00:00Z",
    activity_at: "2026-12-13T05:00:00Z",
    current_turn: 1,
    compaction_generation: 0,
    untrusted_content: false,
  };
}

function makeBootstrap(
  session: Session,
  activeLlmCall?: LLMCallEvent,
  extra?: { active_llm_call_seq?: number; active_llm_call_epoch?: string },
): SessionBootstrap {
  return {
    event_cursor: "cur-1",
    session,
    active_llm_call: activeLlmCall,
    active_llm_call_seq: extra?.active_llm_call_seq,
    active_llm_call_epoch: extra?.active_llm_call_epoch,
    transcript: {
      messages: [],
      turn_clocks: {},
      turn_loads: {},
      watermark: 0,
    },
    progress: { revision: 1, steps: [] },
    turn_clock: {
      session_id: session.id,
      running: session.status === "busy",
      active_ms: 5000,
      work_ms: 5000,
      running_at: session.status === "busy" ? "2026-12-13T05:00:00Z" : undefined,
    },
    findings: { revision: 1, findings: [] },
    queue: { revision: 1, queue_items: [], hold: false, sending: false },
    coordinator: {},
    workers: [],
    checkpoints: [],
    background_outputs: [],
    previews: [],
  };
}

describe("MW03 model wait projection, reconnect, ordering, and session isolation", () => {
  it("produces identical projections from live SSE and SessionBootstrap snapshot", () => {
    const liveStore = createAppStore();
    const snapStore = createAppStore();
    const session = makeSession("sess-1", "busy");
    const callEvent: LLMCallEvent = {
      call_id: "call-1",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      seq: 7,
      wait_phase: "capacity_backoff",
      started_at: "2026-12-13T05:00:00Z",
      next_retry_at: "2026-12-13T05:00:18Z",
      writes: 1,
      scheduled_attempt: 2,
      attempt: 2,
      retry_reason: "capacity",
      tokens: {},
    };

    liveStore.actions.setLLMCallStatus(callEvent);
    snapStore.actions.installSessionBootstrap(makeBootstrap(session, callEvent));

    expect(snapStore.state.sessionActivity["sess-1"]?.llmTurn).toEqual(
      liveStore.state.sessionActivity["sess-1"]?.llmTurn,
    );
    expect(snapStore.state.sessionActivity["sess-1"]?.llmTurn?.retry?.maxAttempts).toBeUndefined();

    const nowMs = Date.parse("2026-12-13T05:00:00Z");
    expect(
      resolveThinkingActivityLabel({
        llmTurnActivity: snapStore.state.sessionActivity["sess-1"]?.llmTurn,
        nowMs,
      }),
    ).toBe("Provider temporarily unavailable. Retrying in 18 seconds.");
  });

  it("clears wait state on headers/first output, finish, and Stop", () => {
    const store = createAppStore();
    store.actions.setLLMCallStatus({
      call_id: "call-1",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      seq: 1,
      wait_phase: "awaiting_response",
      started_at: "2026-12-13T05:00:00Z",
      writes: 1,
      tokens: {},
    });
    expect(
      resolveThinkingActivityLabel({
        llmTurnActivity: store.state.sessionActivity["sess-1"]?.llmTurn,
      }),
    ).toBe("Waiting for a response");

    // Headers arrive: wait_phase omitted, normal activity preserved.
    store.actions.setLLMCallStatus({
      call_id: "call-1",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      seq: 2,
      started_at: "2026-12-13T05:00:00Z",
      writes: 1,
      tokens: {},
    });
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.waitPhase).toBeUndefined();
    expect(
      resolveThinkingActivityLabel({
        llmTurnActivity: store.state.sessionActivity["sess-1"]?.llmTurn,
      }),
    ).toBe("Thinking...");

    // Terminal Stop with uncertain delivery.
    store.actions.setLLMCallStatus({
      call_id: "call-1",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "error",
      seq: 3,
      started_at: "2026-12-13T05:00:00Z",
      writes: 1,
      terminal_cause: "canceled",
      uncertain_delivery: true,
      tokens: {},
    });
    expect(store.state.sessionActivity["sess-1"]?.llmTurn).toMatchObject({
      status: "error",
      terminalCause: "canceled",
      uncertainDelivery: true,
      waitPhase: undefined,
    });
  });

  it("rejects stale events for call A after call B starts, even if call A has a higher or missing seq", () => {
    const store = createAppStore();
    store.actions.setLLMCallStatus({
      call_id: "call-A",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      seq: 10,
      wait_phase: "awaiting_response",
      writes: 1,
      tokens: {},
    });
    // Call B replaces call A.
    store.actions.setLLMCallStatus({
      call_id: "call-B",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      seq: 11,
      wait_phase: "capacity_backoff",
      next_retry_at: "2026-12-13T05:00:12Z",
      writes: 1,
      tokens: {},
    });

    // Delayed event for call A with even a higher seq must NOT replace call B!
    store.actions.setLLMCallStatus({
      call_id: "call-A",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      seq: 99,
      wait_phase: "awaiting_response",
      writes: 1,
      tokens: {},
    });
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.callId).toBe("call-B");
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.waitPhase).toBe("capacity_backoff");
  });

  it("prevents a stale active snapshot from resurrecting a terminated or replaced call", () => {
    const store = createAppStore();
    const session = makeSession("sess-1", "busy");

    store.actions.setLLMCallStatus({
      call_id: "call-A",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      seq: 5,
      wait_phase: "awaiting_response",
      writes: 1,
      tokens: {},
    });
    store.actions.setLLMCallStatus({
      call_id: "call-A",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "error",
      seq: 6,
      terminal_cause: "response_header_timeout",
      uncertain_delivery: true,
      writes: 1,
      tokens: {},
    });

    // Stale snapshot still carrying active call-A must NOT resurrect it.
    store.actions.installSessionBootstrap(
      makeBootstrap(session, {
        call_id: "call-A",
        session_id: "sess-1",
        provider: "openai-1",
        model: "gpt-5",
        status: "active",
        seq: 5,
        wait_phase: "awaiting_response",
        writes: 1,
        tokens: {},
      }),
    );
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.status).toBe("error");
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.terminalCause).toBe("response_header_timeout");
  });

  it("clears active wait on reconnect with no active call and blocks delayed events for the old call", () => {
    const store = createAppStore();
    store.actions.setLLMCallStatus({
      call_id: "call-old",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      seq: 4,
      wait_phase: "capacity_backoff",
      next_retry_at: "2026-12-13T05:00:20Z",
      writes: 1,
      tokens: {},
    });

    // Reconnect snapshot reports no active call after call-old finished at seq 5.
    store.actions.installSessionBootstrap(
      makeBootstrap(makeSession("sess-1", "idle"), undefined, {
        active_llm_call_seq: 5,
      }),
    );
    expect(store.state.sessionActivity["sess-1"]?.llmTurn).toBeUndefined();

    // Delayed event for call-old arrives after reconnect: must be ignored.
    store.actions.setLLMCallStatus({
      call_id: "call-old",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      seq: 5,
      wait_phase: "awaiting_response",
      writes: 2,
      tokens: {},
    });
    expect(store.state.sessionActivity["sess-1"]?.llmTurn).toBeUndefined();
  });

  it("isolates model wait state across rapid session switching", () => {
    const store = createAppStore();
    const s1 = makeSession("sess-1", "busy");
    const s2 = makeSession("sess-2", "busy");

    store.actions.installSessionBootstrap(
      makeBootstrap(s1, {
        call_id: "call-s1",
        session_id: "sess-1",
        provider: "openai-1",
        model: "gpt-5",
        status: "active",
        seq: 1,
        wait_phase: "awaiting_response",
        writes: 1,
        tokens: {},
      }),
    );
    store.actions.installSessionBootstrap(
      makeBootstrap(s2, {
        call_id: "call-s2",
        session_id: "sess-2",
        provider: "openai-1",
        model: "gpt-5",
        status: "active",
        seq: 2,
        wait_phase: "capacity_backoff",
        next_retry_at: "2026-12-13T05:00:15Z",
        writes: 1,
        tokens: {},
      }),
    );

    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.waitPhase).toBe("awaiting_response");
    expect(store.state.sessionActivity["sess-2"]?.llmTurn?.waitPhase).toBe("capacity_backoff");
  });

  it("ignores a stale empty bootstrap captured before call B started", () => {
    const store = createAppStore();
    store.actions.setLLMCallStatus({
      call_id: "call-B",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      epoch: "ep-1",
      seq: 6,
      wait_phase: "awaiting_response",
      writes: 1,
      tokens: {},
    });

    // Empty bootstrap captured at seq 5 before call-B (seq 6) arrived: must NOT clear or tombstone call-B!
    store.actions.installSessionBootstrap(
      makeBootstrap(makeSession("sess-1", "busy"), undefined, {
        active_llm_call_seq: 5,
        active_llm_call_epoch: "ep-1",
      }),
    );
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.callId).toBe("call-B");
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.waitPhase).toBe("awaiting_response");

    // Subsequent update to call-B (seq 7) still applies cleanly.
    store.actions.setLLMCallStatus({
      call_id: "call-B",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      epoch: "ep-1",
      seq: 7,
      wait_phase: "capacity_backoff",
      next_retry_at: "2026-12-13T05:00:25Z",
      writes: 1,
      tokens: {},
    });
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.waitPhase).toBe("capacity_backoff");
  });

  it("applies empty snapshot sequence floor on a fresh client to reject delayed older events", () => {
    const store = createAppStore();
    store.actions.installSessionBootstrap(
      makeBootstrap(makeSession("sess-1", "idle"), undefined, {
        active_llm_call_seq: 5,
        active_llm_call_epoch: "ep-1",
      }),
    );
    expect(store.state.sessionActivity["sess-1"]?.llmTurn).toBeUndefined();

    // Delayed pre-snapshot event (seq 4 <= 5) must be dropped.
    store.actions.setLLMCallStatus({
      call_id: "call-stale",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      epoch: "ep-1",
      seq: 4,
      wait_phase: "awaiting_response",
      writes: 1,
      tokens: {},
    });
    expect(store.state.sessionActivity["sess-1"]?.llmTurn).toBeUndefined();
  });

  it("resets sequence floor on authoritative host restart epoch and blocks old-epoch rollback", () => {
    const store = createAppStore();
    store.actions.installSessionBootstrap(
      makeBootstrap(
        makeSession("sess-1", "busy"),
        {
          call_id: "call-before-restart",
          session_id: "sess-1",
          provider: "openai-1",
          model: "gpt-5",
          status: "active",
          epoch: "ep-1",
          seq: 42,
          wait_phase: "awaiting_response",
          writes: 1,
          tokens: {},
        },
        { active_llm_call_seq: 42, active_llm_call_epoch: "ep-1" },
      ),
    );

    // Host restarts with new epoch ep-2 and empty snapshot at seq 0.
    store.actions.installSessionBootstrap(
      makeBootstrap(makeSession("sess-1", "idle"), undefined, {
        active_llm_call_seq: 0,
        active_llm_call_epoch: "ep-2",
      }),
    );
    expect(store.state.sessionActivity["sess-1"]?.llmTurn).toBeUndefined();

    // New low sequence number seq=1 in ep-2 is accepted!
    store.actions.setLLMCallStatus({
      call_id: "call-after-restart",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      epoch: "ep-2",
      seq: 1,
      wait_phase: "awaiting_response",
      writes: 1,
      tokens: {},
    });
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.callId).toBe("call-after-restart");

    // Delayed old-epoch live event (ep-1, seq=99) CANNOT switch back or overwrite ep-2.
    store.actions.setLLMCallStatus({
      call_id: "call-old-ep",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      epoch: "ep-1",
      seq: 99,
      wait_phase: "capacity_backoff",
      next_retry_at: "2026-12-13T05:00:30Z",
      writes: 1,
      tokens: {},
    });
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.callId).toBe("call-after-restart");

    // Stale old-epoch bootstrap response (ep-1) CANNOT switch back either.
    store.actions.installSessionBootstrap(
      makeBootstrap(
        makeSession("sess-1", "busy"),
        {
          call_id: "call-old-ep-snap",
          session_id: "sess-1",
          provider: "openai-1",
          model: "gpt-5",
          status: "active",
          epoch: "ep-1",
          seq: 100,
          wait_phase: "awaiting_response",
          writes: 1,
          tokens: {},
        },
        { active_llm_call_seq: 100, active_llm_call_epoch: "ep-1" },
      ),
    );
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.callId).toBe("call-after-restart");
  });

  it("applies both active call and higher snapshot sequence floor together", () => {
    const store = createAppStore();
    store.actions.installSessionBootstrap(
      makeBootstrap(
        makeSession("sess-1", "busy"),
        {
          call_id: "call-5",
          session_id: "sess-1",
          provider: "openai-1",
          model: "gpt-5",
          status: "active",
          epoch: "ep-1",
          seq: 5,
          wait_phase: "capacity_backoff",
          next_retry_at: "2026-12-13T05:00:20Z",
          writes: 1,
          tokens: {},
        },
        { active_llm_call_seq: 10, active_llm_call_epoch: "ep-1" },
      ),
    );
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.callId).toBe("call-5");

    // A delayed event at seq 8 (higher than call-5's seq 5, but below snapshot floor 10) is rejected.
    store.actions.setLLMCallStatus({
      call_id: "call-old-8",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      epoch: "ep-1",
      seq: 8,
      wait_phase: "awaiting_response",
      writes: 1,
      tokens: {},
    });
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.callId).toBe("call-5");
  });

  it("preserves active bootstrap and newer live waits across transcript hydration while clearing terminal state", async () => {
    const mockClient = stubClient({
      getActiveWorkflowRun: async () => null,
      listSessionWorkflowRuns: async () => ({ runs: [] }),
      listBlueprints: async () => [],
      listWorkflows: async () => [],
    });
    const emptyTranscript = {
      messages: [],
      watermark: 1,
      turn_clocks: {},
      turn_loads: {},
    };

    // 1. Authoritative bootstrap active_llm_call survives transcript hydration.
    const store1 = createAppStore();
    store1.actions.installSessionBootstrap(
      makeBootstrap(
        makeSession("sess-1", "busy"),
        {
          call_id: "call-boot",
          session_id: "sess-1",
          provider: "openai-1",
          model: "opaque-model-1",
          status: "active",
          epoch: "ep-1",
          seq: 12,
          wait_phase: "awaiting_response",
          started_at: "2026-12-13T05:00:00Z",
          writes: 1,
          tokens: {},
        },
        { active_llm_call_seq: 12, active_llm_call_epoch: "ep-1" },
      ),
    );
    await applySessionTranscriptSnapshot(store1, mockClient, "sess-1", "/repo", emptyTranscript, []);
    expect(store1.state.sessionActivity["sess-1"]?.llmTurn?.callId).toBe("call-boot");
    expect(store1.state.sessionActivity["sess-1"]?.llmTurn?.waitPhase).toBe("awaiting_response");

    // 2. Newer live event arriving after bootstrap also survives transcript hydration.
    store1.actions.setLLMCallStatus({
      call_id: "call-live",
      session_id: "sess-1",
      provider: "openai-1",
      model: "opaque-model-1",
      status: "active",
      epoch: "ep-1",
      seq: 13,
      wait_phase: "capacity_backoff",
      started_at: "2026-12-13T05:00:10Z",
      next_retry_at: "2026-12-13T05:00:25Z",
      writes: 1,
      tokens: {},
    });
    await applySessionTranscriptSnapshot(store1, mockClient, "sess-1", "/repo", emptyTranscript, []);
    expect(store1.state.sessionActivity["sess-1"]?.llmTurn?.callId).toBe("call-live");
    expect(store1.state.sessionActivity["sess-1"]?.llmTurn?.waitPhase).toBe("capacity_backoff");

    // 3. Terminal llmTurn is cleared on transcript hydration, and empty snapshot stays clear.
    store1.actions.setLLMCallStatus({
      call_id: "call-live",
      session_id: "sess-1",
      provider: "openai-1",
      model: "opaque-model-1",
      status: "error",
      epoch: "ep-1",
      seq: 14,
      terminal_cause: "canceled",
      writes: 1,
      tokens: {},
    });
    await applySessionTranscriptSnapshot(store1, mockClient, "sess-1", "/repo", emptyTranscript, []);
    expect(store1.state.sessionActivity["sess-1"]?.llmTurn).toBeUndefined();

    const store2 = createAppStore();
    store2.actions.installSessionBootstrap(
      makeBootstrap(makeSession("sess-2", "idle"), undefined, {
        active_llm_call_seq: 5,
        active_llm_call_epoch: "ep-1",
      }),
    );
    await applySessionTranscriptSnapshot(store2, mockClient, "sess-2", "/repo", emptyTranscript, []);
    expect(store2.state.sessionActivity["sess-2"]?.llmTurn).toBeUndefined();
  });

  it("does not let a replayed earlier tool_calls message clear an active model wait", () => {
    const store = createAppStore();
    store.actions.installSessionBootstrap(
      makeBootstrap(
        makeSession("sess-1", "busy"),
        {
          call_id: "call-active",
          session_id: "sess-1",
          provider: "openai-1",
          model: "opaque-model-1",
          status: "active",
          epoch: "ep-1",
          seq: 20,
          wait_phase: "awaiting_response",
          started_at: "2026-12-13T05:00:00Z",
          writes: 1,
          tokens: {},
        },
        { active_llm_call_seq: 20, active_llm_call_epoch: "ep-1" },
      ),
    );
    const applied = applyMessageEvent(store, {
      session_id: "sess-1",
      op: "append",
      message: {
        id: "msg-replayed-tool",
        role: "assistant",
        origin: "model",
        authority: "none",
        trust_tier: "trusted",
        content: "",
        created_at: "2026-12-13T04:59:50Z",
        tool_calls: [{ id: "tc-old", name: "read", args: {} }],
      },
    });
    expect(applied).toBe(true);
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.callId).toBe("call-active");
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.waitPhase).toBe("awaiting_response");
  });

  it("ignores unsequenced active or empty snapshots after a newer sequenced live event", () => {
    const store = createAppStore();
    store.actions.setLLMCallStatus({
      call_id: "call-live",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      epoch: "ep-1",
      seq: 10,
      wait_phase: "awaiting_response",
      writes: 1,
      tokens: {},
    });

    // Unsequenced active snapshot must not overwrite or tombstone the newer live call.
    store.actions.installSessionBootstrap(
      makeBootstrap(makeSession("sess-1", "busy"), {
        call_id: "call-unseq",
        session_id: "sess-1",
        provider: "openai-1",
        model: "gpt-5",
        status: "active",
        wait_phase: "capacity_backoff",
        next_retry_at: "2026-12-13T05:00:20Z",
        writes: 1,
        tokens: {},
      }),
    );
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.callId).toBe("call-live");
    expect(store.state.sessionActivity["sess-1"]?.llmTurn?.waitPhase).toBe("awaiting_response");

    // Subsequent live terminal event for call-live still applies cleanly.
    store.actions.setLLMCallStatus({
      call_id: "call-live",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "error",
      epoch: "ep-1",
      seq: 11,
      terminal_cause: "response_header_timeout",
      uncertain_delivery: true,
      writes: 1,
      tokens: {},
    });
    expect(store.state.sessionActivity["sess-1"]?.llmTurn).toMatchObject({
      callId: "call-live",
      status: "error",
      terminalCause: "response_header_timeout",
      uncertainDelivery: true,
    });

    // Unsequenced active snapshot after a sequenced terminal event must not overwrite terminal state.
    store.actions.installSessionBootstrap(
      makeBootstrap(makeSession("sess-1", "busy"), {
        call_id: "call-unseq-2",
        session_id: "sess-1",
        provider: "openai-1",
        model: "gpt-5",
        status: "active",
        wait_phase: "awaiting_response",
        writes: 1,
        tokens: {},
      }),
    );
    expect(store.state.sessionActivity["sess-1"]?.llmTurn).toMatchObject({
      callId: "call-live",
      status: "error",
      terminalCause: "response_header_timeout",
      uncertainDelivery: true,
    });

    // Unsequenced empty snapshot in the same epoch must not clear sequenced terminal state.
    store.actions.installSessionBootstrap(
      makeBootstrap(makeSession("sess-1", "idle"), undefined, {
        active_llm_call_epoch: "ep-1",
      }),
    );
    expect(store.state.sessionActivity["sess-1"]?.llmTurn).toMatchObject({
      callId: "call-live",
      status: "error",
      terminalCause: "response_header_timeout",
      uncertainDelivery: true,
    });

    // Authoritative host restart epoch still resets the floor and clears old state.
    store.actions.installSessionBootstrap(
      makeBootstrap(makeSession("sess-1", "idle"), undefined, {
        active_llm_call_seq: 0,
        active_llm_call_epoch: "ep-2",
      }),
    );
    expect(store.state.sessionActivity["sess-1"]?.llmTurn).toBeUndefined();
  });
});
