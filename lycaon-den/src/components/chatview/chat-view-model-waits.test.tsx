import { flush } from "solid-js";
import { cleanup, render, screen } from "@solidjs/testing-library";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Session, SessionBootstrap } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { mockProjectsStore } from "../../test/projects-fixture.ts";
import { ComposerActivityIndicator } from "./ComposerActivityIndicator.tsx";
import { createChatViewActivity } from "./chat-view-activity.ts";

function makeSession(status: Session["status"] = "busy"): Session {
  return {
    mode: "agent",
    started: true,
    root_session_id: "sess-1",
    id: "sess-1",
    project_id: "proj-1",
    owner_person_id: "00000000-0000-4000-8000-000000000002",
    workspace_path: "/workspace",
    posture: "build",
    status,
    created_at: "2026-12-13T06:00:00Z",
    activity_at: "2026-12-13T06:00:00Z",
    updated_at: "2026-12-13T06:00:00Z",
    current_turn: 1,
    compaction_generation: 0,
    untrusted_content: false,
  };
}

function makeBootstrap(activeCall?: SessionBootstrap["active_llm_call"]): SessionBootstrap {
  return {
    event_cursor: "cur-1",
    session: makeSession("busy"),
    active_llm_call: activeCall,
    active_llm_call_seq: activeCall?.seq ?? 10,
    active_llm_call_epoch: activeCall?.epoch ?? "ep-1",
    transcript: { messages: [], turn_clocks: {}, turn_loads: {}, watermark: 0 },
    progress: { revision: 1, steps: [] },
    turn_clock: {
      session_id: "sess-1",
      running: true,
      active_ms: 45_000,
      work_ms: 45_000,
      running_at: "2026-12-13T06:00:00Z",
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

describe("chat-view model wait presentation", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-12-13T06:01:05Z"));
  });

  afterEach(() => {
    cleanup();
    vi.useRealTimers();
  });

  it("uses logical call startedAt for elapsed clock during waits, survives reconnect, and resumes turn clock on headers", () => {
    const appStore = createAppStore();
    appStore.actions.installSessionBootstrap(
      makeBootstrap({
        call_id: "call-1",
        session_id: "sess-1",
        provider: "openai-1",
        model: "gpt-5",
        status: "active",
        epoch: "ep-1",
        seq: 10,
        wait_phase: "capacity_backoff",
        started_at: "2026-12-13T06:01:00Z",
        next_retry_at: "2026-12-13T06:01:23Z",
        writes: 1,
        scheduled_attempt: 2,
        attempt: 2,
        retry_reason: "capacity",
        tokens: {},
      }),
    );

    let activityRef!: ReturnType<typeof createChatViewActivity>;
    render(() => {
      const activity = createChatViewActivity({
        appStore,
        recents: createRecentsStore(),
        projects: mockProjectsStore(),
        projectId: "proj-1",
        projectDir: "/workspace",
        sessionId: "sess-1",
        hasInitialPrompt: false,
        onOpenWorker: () => {},
        onOpenFiles: () => {},
        onSend: () => {},
        onStop: () => {},
      });
      activityRef = activity;
      return (
        <ComposerActivityIndicator
          present={activity.chatLive()}
          activityLabel={activity.thinkingLabel()}
          turnClock={activity.effectiveTurnClock()}
        />
      );
    });
    flush();

    // Logical call started 5s ago, while turn_clock had 45s of prior tool time.
    expect(activityRef.effectiveTurnClock()?.active_ms).toBe(0);
    expect(activityRef.effectiveTurnClock()?.running_at).toBe("2026-12-13T06:01:00Z");
    expect(appStore.state.turnClock?.active_ms).toBe(45_000);
    expect(screen.getByText("Provider temporarily unavailable. Retrying in 18 seconds.")).toBeTruthy();

    // Countdown ticks bypass createThinkingLabelHold.
    vi.advanceTimersByTime(1000);
    flush();
    expect(screen.getByText("Provider temporarily unavailable. Retrying in 17 seconds.")).toBeTruthy();

    // Transition to awaiting_response, then clear waitPhase on final headers:
    // visible wait label clears immediately despite createThinkingLabelHold,
    // and the normal turn clock resumes intact.
    appStore.actions.setLLMCallStatus({
      call_id: "call-1",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      epoch: "ep-1",
      seq: 11,
      wait_phase: "awaiting_response",
      started_at: "2026-12-13T06:01:00Z",
      writes: 2,
      tokens: {},
    });
    flush();
    expect(screen.getByText("Waiting for a response")).toBeTruthy();

    appStore.actions.setLLMCallStatus({
      call_id: "call-1",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      epoch: "ep-1",
      seq: 12,
      started_at: "2026-12-13T06:01:00Z",
      writes: 2,
      tokens: {},
    });
    flush();
    expect(screen.getByText("Thinking...")).toBeTruthy();
    expect(activityRef.effectiveTurnClock()?.active_ms).toBe(45_000);
  });
});
