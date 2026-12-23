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

function makeCapacityBackoffCall(
  overrides: Partial<NonNullable<SessionBootstrap["active_llm_call"]>> = {},
): NonNullable<SessionBootstrap["active_llm_call"]> {
  return {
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
    ...overrides,
  };
}

function mountModelWaitActivity(activeCall?: SessionBootstrap["active_llm_call"]) {
  const appStore = createAppStore();
  appStore.actions.installSessionBootstrap(makeBootstrap(activeCall));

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
  return { appStore, activity: activityRef };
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
    const { appStore, activity } = mountModelWaitActivity(makeCapacityBackoffCall());

    // Logical call started 5s ago, while turn_clock had 45s of prior tool time.
    expect(activity.effectiveTurnClock()?.active_ms).toBe(0);
    expect(activity.effectiveTurnClock()?.running_at).toBe("2026-12-13T06:01:00Z");
    expect(appStore.state.turnClock?.active_ms).toBe(45_000);
    expect(screen.getByText("Provider temporarily unavailable. Retrying in 18 seconds.")).toBeTruthy();

    vi.advanceTimersByTime(1000);
    flush();
    expect(screen.getByText("Provider temporarily unavailable. Retrying in 17 seconds.")).toBeTruthy();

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
    expect(activity.effectiveTurnClock()?.active_ms).toBe(45_000);
  });

  it("resamples immediately on off-boundary wait exit and keeps the original 5s sampling cadence", () => {
    const { appStore } = mountModelWaitActivity();
    expect(screen.getByText("Thinking...")).toBeTruthy();

    vi.advanceTimersByTime(1000);
    appStore.actions.setLLMCallStatus(
      makeCapacityBackoffCall({
        seq: 11,
        started_at: "2026-12-13T06:01:06Z",
        next_retry_at: "2026-12-13T06:01:24Z",
      }),
    );
    flush();
    expect(screen.getByText("Provider temporarily unavailable. Retrying in 18 seconds.")).toBeTruthy();

    vi.advanceTimersByTime(1000);
    flush();
    expect(screen.getByText("Provider temporarily unavailable. Retrying in 17 seconds.")).toBeTruthy();

    vi.advanceTimersByTime(300);
    appStore.actions.setLLMCallStatus({
      call_id: "call-1",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      epoch: "ep-1",
      seq: 12,
      started_at: "2026-12-13T06:01:06Z",
      writes: 2,
      tokens: {},
    });
    flush();
    expect(screen.getByText("Thinking...")).toBeTruthy();

    // Progress updates do not touch immediate(); they must stay held until the original 5s tick.
    appStore.actions.setProgress("sess-1", appStore.state.sessionViewEpoch, {
      revision: 2,
      steps: [{ state: "pending", label: "Reviewing changes" }],
    });
    flush();
    expect(screen.getByText("Thinking...")).toBeTruthy();

    vi.advanceTimersByTime(2699);
    flush();
    expect(screen.getByText("Thinking...")).toBeTruthy();

    vi.advanceTimersByTime(1);
    flush();
    expect(screen.getByText("Reviewing changes...")).toBeTruthy();
  });

  it("keeps overlapping immediate signals live across wait exit until all immediate signals clear", () => {
    const { appStore } = mountModelWaitActivity(makeCapacityBackoffCall());
    expect(screen.getByText("Provider temporarily unavailable. Retrying in 18 seconds.")).toBeTruthy();

    vi.advanceTimersByTime(1200);
    appStore.actions.setActivity({
      activity_id: "cred-1",
      session_id: "sess-1",
      kind: "indexing_credentials",
      status: "active",
      role: "coordinator",
      seq: 1,
      epoch: "ep-1",
      started_at: "2026-12-13T06:01:06Z",
      indexing: { root_id: "home", root_label: "Home", directories_visited: 2, credential_files_read: 1 },
    });
    appStore.actions.setLLMCallStatus({
      call_id: "call-1",
      session_id: "sess-1",
      provider: "openai-1",
      model: "gpt-5",
      status: "active",
      epoch: "ep-1",
      seq: 11,
      started_at: "2026-12-13T06:01:00Z",
      writes: 2,
      tokens: {},
    });
    flush();
    expect(screen.getByText("Checking credential files in Home · 2 folders · 1 file...")).toBeTruthy();

    vi.advanceTimersByTime(300);
    appStore.actions.setActivity({
      activity_id: "cred-1",
      session_id: "sess-1",
      kind: "indexing_credentials",
      status: "active",
      role: "coordinator",
      seq: 2,
      epoch: "ep-1",
      started_at: "2026-12-13T06:01:06Z",
      indexing: { root_id: "home", root_label: "Home", directories_visited: 5, credential_files_read: 3 },
    });
    flush();
    expect(screen.getByText("Checking credential files in Home · 5 folders · 3 files...")).toBeTruthy();

    vi.advanceTimersByTime(600);
    appStore.actions.setActivity({
      activity_id: "cred-1",
      session_id: "sess-1",
      kind: "indexing_credentials",
      status: "done",
      role: "coordinator",
      seq: 3,
      epoch: "ep-1",
      started_at: "2026-12-13T06:01:06Z",
    });
    flush();
    expect(screen.getByText("Thinking...")).toBeTruthy();

    appStore.actions.setProgress("sess-1", appStore.state.sessionViewEpoch, {
      revision: 2,
      steps: [{ state: "pending", label: "Reviewing changes" }],
    });
    flush();
    expect(screen.getByText("Thinking...")).toBeTruthy();
  });
});
