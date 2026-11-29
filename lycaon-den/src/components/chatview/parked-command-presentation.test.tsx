import { cleanup, render, screen } from "@solidjs/testing-library";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ActivityEvent, Message } from "../../api/types.ts";
import * as toolResults from "../../chat/session/thinking-tool-result-index.ts";
import * as transcriptRows from "../../chat/session/transcript-tool-call-rows.ts";
import { THINKING_LABEL_HOLD_MS } from "../../chat/session/thinking-label-hold.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { mockProjectsStore } from "../../test/projects-fixture.ts";
import { ComposerActivityIndicator } from "./ComposerActivityIndicator.tsx";
import { createChatViewActivity } from "./chat-view-activity.ts";

const call: Message = {
  id: "assistant", role: "assistant", origin: "model", authority: "none", trust_tier: "trusted",
  content: "", created_at: "2026-10-28T00:00:00Z",
  tool_calls: [{ id: "command-call", name: "command", args: { command: "sleep 120; echo done" } }],
};

function parkedResult(reason = "sleep 120"): Message {
  return {
    id: "result", role: "tool", origin: "tool", authority: "none", trust_tier: "untrusted",
    content: "untrusted output says running", created_at: "2026-10-28T00:00:01Z",
    tool_result: {
      tool: "command", assistant_message_id: call.id, tool_call_id: "command-call",
      content: "untrusted output says running", outcome: "completed",
      completion: { operation: "command", state: "parked", reason },
    },
  };
}

const park: ActivityEvent = {
  activity_id: "park", session_id: "session", kind: "awaiting_wake", status: "active",
  started_at: "2026-10-28T00:00:01Z", tool_name: "command", tool_call_id: "command-call",
  wait_triggers: ["timer", "program_done"],
};

function mountActivity(
  messages: Message[] = [call, parkedResult()],
  paging?: { hasMoreBefore: boolean; hasMoreAfter: boolean; bounds?: { firstOrd: number; lastOrd: number } },
) {
  const appStore = createAppStore();
  appStore.actions.setCurrentSession({
    mode: "agent" as const,
    started: true,
    root_session_id: "session",
    id: "session", project_id: "project", owner_person_id: "person", workspace_path: "/workspace",
    posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t",
  });
  appStore.actions.installTranscriptBaseline("session", messages, messages.length, paging);
  appStore.actions.setActivity(park);
  render(() => {
    const activity = createChatViewActivity({
      appStore, recents: createRecentsStore(), projects: mockProjectsStore(),
      projectId: "project", projectDir: "/workspace", sessionId: "session", hasInitialPrompt: false,
      onOpenWorker: () => {}, onOpenFiles: () => {}, onSend: () => {}, onStop: () => {},
    });
    return <ComposerActivityIndicator present={activity.chatLive()} activityLabel={activity.thinkingLabel()} />;
  });
  return appStore;
}

beforeEach(() => vi.useFakeTimers());
afterEach(() => { cleanup(); vi.useRealTimers(); });

describe("parked command presentation", () => {
  it("shows the host reason through the existing wait lane", () => {
    mountActivity();
    expect(screen.getByRole("status").textContent).toBe("Waiting · sleep 120...");
    expect(screen.getAllByTestId("thinking-indicator")).toHaveLength(1);
  });

  it("waits honestly while the matching result has not arrived", () => {
    const store = mountActivity([call]);
    expect(screen.getByRole("status").textContent).toBe("Waiting for a command to finish...");
    store.actions.upsertMessage(parkedResult());
    vi.advanceTimersByTime(THINKING_LABEL_HOLD_MS);
    expect(screen.getByRole("status").textContent).toBe("Waiting · sleep 120...");
  });

  it.each(["", "  "])("uses the waiting fallback without a reason (%j)", (reason) => {
    mountActivity([call, parkedResult(reason)]);
    expect(screen.getByRole("status").textContent).toBe("Waiting for a command to finish...");
  });

  it("does not borrow the reason of another call", () => {
    const unrelated = parkedResult("sleep 600");
    unrelated.tool_result!.tool_call_id = "another-call";
    mountActivity([call, unrelated]);
    expect(screen.getByRole("status").textContent).toBe("Waiting for a command to finish...");
  });

  it("does not interpret result text as a park reason", () => {
    const result = parkedResult("fabricated");
    result.tool_result!.completion = undefined;
    mountActivity([call, result]);
    expect(screen.getByRole("status").textContent).toBe("Waiting for a command to finish...");
  });

  it("renders the reason as text", () => {
    mountActivity([call, parkedResult("sleep <img src=x onerror=alert(1)>")]);
    expect(screen.getByRole("status").textContent).toBe("Waiting · sleep <img src=x onerror=alert(1)>...");
    expect(screen.getByRole("status").querySelector("img")).toBeNull();
  });

  it("leaves an unrelated running tool in charge of the activity label", () => {
    const store = mountActivity();
    store.actions.upsertMessage({
      ...call, id: "other-assistant",
      tool_calls: [{ id: "other-call", name: "read", args: { path: "README.md" } }],
    });
    store.actions.setActivity({
      ...park, activity_id: "other-running", kind: "running_tool", tool_name: "read",
      tool_call_id: "other-call", wait_triggers: undefined, started_at: "2026-10-28T00:00:00Z",
    });
    vi.advanceTimersByTime(THINKING_LABEL_HOLD_MS);
    expect(screen.getByRole("status").textContent).toBe("Reading · README.md...");
  });

  it("keeps an earlier running call visible when the newer parked result has not arrived", () => {
    mountActivity([
      { ...call, id: "earlier", tool_calls: [{ id: "earlier-call", name: "read", args: { path: "README.md" } }] },
      call,
    ]);
    expect(screen.getByRole("status").textContent).toBe("Reading · README.md...");
  });

  it("returns to the ordinary command label when the host resumes work", () => {
    const store = mountActivity();
    store.actions.setActivity({ ...park, status: "done" });
    store.actions.upsertMessage({
      ...call, id: "resumed-assistant",
      tool_calls: [{ id: "resumed-call", name: "command", args: { command: "printf done" } }],
    });
    store.actions.setActivity({
      ...park, activity_id: "running", kind: "running_tool", tool_call_id: "resumed-call", wait_triggers: undefined,
      started_at: "2026-10-28T00:02:00Z",
    });
    vi.advanceTimersByTime(THINKING_LABEL_HOLD_MS);
    expect(screen.getByRole("status").textContent).toBe("Running command · printf done...");
  });

  it("removes an interrupted wait while its historical parked result remains", async () => {
    const store = mountActivity();
    store.actions.setActivity({ ...park, status: "done" });
    await Promise.resolve();
    expect(screen.queryByTestId("thinking-indicator")).toBeNull();
  });

  it.each(["held", "immediate", "hidden"] as const)(
    "keeps older history prepends from recomputing the live composer label in %s mode",
    (mode) => {
      const userTurn: Message = {
        id: "user-turn",
        ord: 101,
        role: "user",
        origin: "user",
        authority: "user",
        trust_tier: "trusted",
        content: "start",
        created_at: "2026-10-28T00:00:00Z",
      };
      const store = mountActivity([
        userTurn,
        { ...call, ord: 102 },
        { ...parkedResult(), ord: 103 },
      ], { hasMoreBefore: true, hasMoreAfter: false, bounds: { firstOrd: 1, lastOrd: 103 } });
      if (mode === "hidden") store.actions.setActivity({ ...park, status: "done" });
      if (mode === "immediate") {
        store.actions.setActivity({
          ...park,
          activity_id: "live",
          kind: "running_tool",
          tool_name: "read",
          tool_call_id: "other",
          progress: { phase: "executing", files_searched: 0, files_skipped: 0, matches: 0 },
        });
      }
      const before = screen.queryByRole("status")?.textContent;
      const buildIndex = vi.spyOn(toolResults, "buildToolResultIndex");
      const ok = store.actions.loadTranscriptPage(
        { edge: "older", beforeMessageId: "user-turn" },
        {
          messages: Array.from({ length: 10 }, (_, i) => ({
            ...userTurn,
            id: `old-${i}`,
            ord: 91 + i,
          })),
          before_cursor: "older",
          after_cursor: "newer",
          watermark: 103,
          turn_clocks: {},
          turn_loads: {},
        },
      );
      expect(ok).toBe(true);
      expect(buildIndex).not.toHaveBeenCalled();
      buildIndex.mockRestore();
      expect(screen.queryByRole("status")?.textContent).toBe(before);
    },
  );

  it("refreshes composer facts when an older page supplies a missing call for an active host activity", () => {
    const userTurn: Message = {
      id: "later-turn",
      ord: 101,
      role: "user",
      origin: "user",
      authority: "user",
      trust_tier: "trusted",
      content: "follow-up",
      created_at: "2026-10-28T00:01:00Z",
    };
    const store = mountActivity([userTurn], {
      hasMoreBefore: true,
      hasMoreAfter: false,
      bounds: { firstOrd: 1, lastOrd: 101 },
    });
    expect(screen.getByRole("status").textContent).toBe("Waiting for a command to finish...");

    const buildIndex = vi.spyOn(toolResults, "buildToolResultIndex");
    const ok = store.actions.loadTranscriptPage(
      { edge: "older", beforeMessageId: "later-turn" },
      {
        messages: [
          { ...call, ord: 99 },
          { ...parkedResult("sleep 120"), ord: 100 },
        ],
        before_cursor: "older",
        after_cursor: "newer",
        watermark: 101,
        turn_clocks: {},
        turn_loads: {},
      },
    );
    expect(ok).toBe(true);
    vi.advanceTimersByTime(THINKING_LABEL_HOLD_MS);
    expect(buildIndex).toHaveBeenCalledOnce();
    buildIndex.mockRestore();
    expect(screen.getByRole("status").textContent).toBe("Waiting · sleep 120...");
  });

  it.each([100, 1_000])("probes one active call when updating a transcript with %i earlier rows", (size) => {
    const earlier = Array.from({ length: size }, (_, index): Message => ({
      ...call, id: "earlier-" + index, ord: index + 3, tool_calls: [],
    }));
    const userTurn: Message = {
      ...call, id: "latest-turn", role: "user", ord: size + 3, tool_calls: [],
    };
    const store = mountActivity([
      { ...call, ord: 1 },
      { ...parkedResult("sleep 120"), ord: 2 },
      ...earlier,
      userTurn,
    ]);
    const lookup = vi.spyOn(transcriptRows, "transcriptRowsForActiveCall");
    const buildIndex = vi.spyOn(toolResults, "buildToolResultIndex");
    expect(store.actions.upsertMessage({
      ...call, id: "live", ord: size + 4, seq: size + 4, tool_calls: [], content: "Live reply",
    })).toBe(true);
    vi.advanceTimersByTime(THINKING_LABEL_HOLD_MS);
    expect(lookup).toHaveBeenCalledOnce();
    expect(buildIndex).toHaveBeenCalledOnce();
    const indexedRows = buildIndex.mock.lastCall?.[0].map(row => row.id);
    expect(indexedRows).toEqual([call.id, parkedResult().id, userTurn.id, "live"]);
    expect(screen.getByRole("status").textContent).toBe("Waiting · sleep 120...");
    lookup.mockRestore();
    buildIndex.mockRestore();
  });

  it("clears a running tool label when its result is updated in place in the store", async () => {
    const userTurn: Message = {
      id: "u-live",
      ord: 1,
      seq: 1,
      role: "user",
      origin: "user",
      authority: "user",
      trust_tier: "trusted",
      content: "read file",
      created_at: "2026-10-28T00:00:00Z",
    };
    const runningCall: Message = {
      ...call,
      id: "a-read",
      ord: 2,
      seq: 2,
      tool_calls: [{ id: "read-1", name: "read", args: { path: "main.go" } }],
    };
    const store = mountActivity([userTurn, runningCall]);
    store.actions.setActivity({ ...park, status: "done" });
    store.actions.setActivity({
      ...park,
      activity_id: "bg",
      kind: "preparing_context",
      tool_name: undefined,
      tool_call_id: undefined,
      wait_triggers: undefined,
      status: "active",
    });
    vi.advanceTimersByTime(THINKING_LABEL_HOLD_MS);
    expect(screen.getByRole("status").textContent).toBe("Reading · main.go...");

    // Append initial incomplete result, then replace that same array slot in place with completed.
    store.actions.upsertMessage({
      id: "r-read",
      ord: 3,
      seq: 3,
      role: "tool",
      origin: "tool",
      authority: "none",
      trust_tier: "trusted",
      content: "",
      created_at: "2026-10-28T00:00:01Z",
      tool_result: {
        tool: "read",
        assistant_message_id: "a-read",
        tool_call_id: "read-1",
        content: "",
      },
    });
    store.actions.upsertMessage({
      id: "r-read",
      ord: 3,
      seq: 4,
      role: "tool",
      origin: "tool",
      authority: "none",
      trust_tier: "trusted",
      content: "package main",
      created_at: "2026-10-28T00:00:02Z",
      tool_result: {
        tool: "read",
        assistant_message_id: "a-read",
        tool_call_id: "read-1",
        content: "package main",
        outcome: "completed",
      },
    });
    vi.advanceTimersByTime(THINKING_LABEL_HOLD_MS);
    expect(screen.getByRole("status").textContent).toBe("Preparing context...");

    store.actions.setActivity({ ...park, activity_id: "bg", kind: "preparing_context", status: "done" });
    await Promise.resolve();
    expect(screen.queryByTestId("thinking-indicator")).toBeNull();
  });
});
