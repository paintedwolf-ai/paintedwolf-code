import { describe, expect, it } from "vitest";
import { createAppStore } from "./app-state.ts";
import { resolveThinkingActivityLabel } from "../chat/session/thinking-activity-label.ts";
import type { LLMCallEvent, Session, SessionBootstrap } from "../api/types.ts";

function makeSession(id: string, status: Session["status"] = "busy"): Session {
  return {
    id,
    project_id: "proj-1",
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
): SessionBootstrap {
  return {
    event_cursor: "cur-1",
    session,
    active_llm_call: activeLlmCall,
    transcript: {
      messages: [],
      total: 0,
      has_more: false,
      turn_clocks: {},
      turn_loads: {},
    },
    progress: { steps: [] },
    turn_clock: { running: session.status === "busy", active_ms: 5000, started_at: "2026-12-13T05:00:00Z" },
    findings: { items: [], total: 0 },
    queue: { revision: 1, items: [], held: false, sending: false },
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

    // Reconnect snapshot reports no active call.
    store.actions.installSessionBootstrap(makeBootstrap(makeSession("sess-1", "idle"), undefined));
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
});
