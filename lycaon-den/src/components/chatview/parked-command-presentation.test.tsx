import { flush } from "solid-js";
import { cleanup, render, screen } from "@solidjs/testing-library";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ActivityEvent, Message } from "../../api/types.ts";
import * as toolResults from "../../chat/session/thinking-tool-result-index.ts";
import * as transcriptRows from "../../chat/session/transcript-tool-call-rows.ts";
import { COMPOSER_STATUS_HIDE_SETTLE_MS } from "../../chat/composer/composer-status-settle.ts";
import { THINKING_LABEL_HOLD_MS } from "../../chat/session/thinking-label-hold.ts";
import {
  applyBackgroundProcessEvent,
  applyBackgroundProcessOutputs,
  resetBackgroundProcessStoreForTests,
} from "../../chat/tool/background-process-store.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { verboseModePref } from "../../settings/system/debug-prefs.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { mockProjectsStore } from "../../test/projects-fixture.ts";
import { ComposerActivityIndicator } from "./ComposerActivityIndicator.tsx";
import { createChatViewActivity } from "./chat-view-activity.ts";
import {
  INCIDENT_HANDLE,
  INCIDENT_SESSION,
  backgroundCommandMessages,
  mountCoordinatorChat,
  openSpanCardIfClosed,
  waitAssistantMessage,
  waitRunningActivity,
  waitSettledResult,
} from "./test/parked-command-fixtures.tsx";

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
  role: "coordinator", seq: 2, epoch: "epoch-1", started_at: "2026-10-28T00:00:01Z", tool_name: "command", tool_call_id: "command-call",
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
afterEach(() => {
  cleanup();
  resetBackgroundProcessStoreForTests();
  setLycaonClientForTest(null);
  vi.useRealTimers();
});

const TERMINAL_WAIT_DELIVERY_LABEL = "Command finished · waiting for result delivery";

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
    flush();
    flush(() => vi.advanceTimersByTime(THINKING_LABEL_HOLD_MS));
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
      tool_call_id: "other-call", wait_triggers: undefined, role: "coordinator", seq: 1, epoch: "epoch-1", started_at: "2026-10-28T00:00:00Z",
    });
    flush();
    flush(() => vi.advanceTimersByTime(THINKING_LABEL_HOLD_MS));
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
      role: "coordinator", seq: 3, epoch: "epoch-1", started_at: "2026-10-28T00:02:00Z",
    });
    flush();
    flush(() => vi.advanceTimersByTime(THINKING_LABEL_HOLD_MS));
    expect(screen.getByRole("status").textContent).toBe("Running command · printf done...");
  });

  it("removes an interrupted wait while its historical parked result remains", async () => {
    const store = mountActivity();
    store.actions.setActivity({ ...park, status: "done" });
    flush();
    await Promise.resolve();
    flush();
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
    flush();
    flush(() => vi.advanceTimersByTime(THINKING_LABEL_HOLD_MS));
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
    flush();
    flush(() => vi.advanceTimersByTime(THINKING_LABEL_HOLD_MS));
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
    flush();
    flush(() => vi.advanceTimersByTime(THINKING_LABEL_HOLD_MS));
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
    flush();
    flush(() => vi.advanceTimersByTime(THINKING_LABEL_HOLD_MS));
    expect(screen.getByRole("status").textContent).toBe("Preparing context...");

    store.actions.setActivity({ ...park, activity_id: "bg", kind: "preparing_context", status: "done" });
    flush();
    await Promise.resolve();
    flush();
    expect(screen.queryByTestId("thinking-indicator")).toBeNull();
  });
});

describe("terminal background command wait delivery presentation", () => {
  it("settles the command card, clears held running labels, keeps the grouped Wait row in the active orange card, and clears on delivery without advancing timers", async () => {
    expect(verboseModePref()).toBe(false);
    applyBackgroundProcessEvent({
      session_id: INCIDENT_SESSION,
      process_id: INCIDENT_HANDLE,
      stream: "stdout",
      text: "running suite\n",
      end_offset: 14,
      running: true,
    });
    const { appStore, container } = mountCoordinatorChat([
      ...backgroundCommandMessages(),
      ...waitAssistantMessage("wait-35", [INCIDENT_HANDLE], true),
    ]);
    const waitAct: ActivityEvent = {
      ...waitRunningActivity("wait-35"), kind: "awaiting_wake",
      wait_delivery: "waiting", wait_triggers: ["process_done"], wait_handles: [INCIDENT_HANDLE],
    };
    appStore.actions.setActivity(waitAct);
    flush();

    const spans = () => [...container.querySelectorAll<HTMLElement>("[data-testid='activity-span-card']")];
    expect(spans()).toHaveLength(2);
    const [cmdSpan, waitSpan] = spans();
    expect(cmdSpan!.getAttribute("data-status")).toBe("running");
    expect(waitSpan!.getAttribute("data-status")).toBe("running");
    expect(screen.getByTestId("thinking-indicator").textContent).toBe("Waiting for a command to finish...");

    flush(() => openSpanCardIfClosed(cmdSpan!));
    flush(() => openSpanCardIfClosed(waitSpan!));
    const cmdRow = cmdSpan!.querySelector<HTMLElement>("[data-tool-call-id='cmd-34']")!;
    const waitRowBefore = waitSpan!.querySelector<HTMLElement>("[data-tool-call-id='wait-35']")!;
    expect(cmdRow.getAttribute("data-status")).toBe("running");
    expect(waitRowBefore).not.toBeNull();
    expect(waitRowBefore.getAttribute("data-status")).toBe("running");
    const waitPartId = waitRowBefore.getAttribute("data-tool-part-id");

    // Process exits at 09:00:40 while wait-35 remains pending (no timer advance).
    applyBackgroundProcessEvent({
      session_id: INCIDENT_SESSION,
      process_id: INCIDENT_HANDLE,
      stream: "exit",
      end_offset: 14,
      running: false,
      exit_code: 0,
      termination_reason: "exited",
    });

    appStore.actions.setActivity({ ...waitAct, wait_delivery: "report_pending", seq: waitAct.seq + 1 });
    flush();
    expect(cmdSpan!.getAttribute("data-status")).toBe("done");
    expect(cmdRow.getAttribute("data-status")).toBe("done");
    expect(screen.getByTestId("thinking-indicator").textContent).toBe(`${TERMINAL_WAIT_DELIVERY_LABEL}...`);
    expect(waitSpan!.getAttribute("data-status")).toBe("running");
    expect(waitSpan!.querySelector(".den-activity-span-name")?.textContent).toBe(TERMINAL_WAIT_DELIVERY_LABEL);
    expect(waitSpan!.querySelector(":scope > .den-transcript-disclosure-header")?.getAttribute("aria-label"))
      .toContain(`${TERMINAL_WAIT_DELIVERY_LABEL}, running`);
    expect(waitRowBefore.textContent).toContain(TERMINAL_WAIT_DELIVERY_LABEL);

    // Host credential-reconciliation phase opens and closes before wait settles.
    const credAct: ActivityEvent = {
      activity_id: "cred-1",
      session_id: INCIDENT_SESSION,
      kind: "indexing_credentials",
      status: "active",
      role: "coordinator", seq: 1, epoch: "epoch-1", started_at: "2026-11-23T17:01:24Z",
      indexing: { root_id: "r1", root_label: "web_app", directories_visited: 214, credential_files_read: 3 },
    };
    appStore.actions.setActivity(credAct);
    flush();
    expect(screen.getByTestId("thinking-indicator").textContent)
      .toBe("Checking credential files in web_app · 214 folders · 3 files...");
    expect(waitSpan!.getAttribute("data-status")).toBe("running");
    expect(waitSpan!.querySelector(".den-activity-span-name")?.textContent)
      .toBe("Checking credential files in web_app · 214 folders · 3 files");

    appStore.actions.setActivity({ ...credAct, status: "done" });
    flush();
    expect(screen.getByTestId("thinking-indicator").textContent).toBe(`${TERMINAL_WAIT_DELIVERY_LABEL}...`);
    expect(waitSpan!.querySelector(".den-activity-span-name")?.textContent).toBe(TERMINAL_WAIT_DELIVERY_LABEL);

    // Deliver benign wait result and settle session activity.
    appStore.actions.upsertMessage(waitSettledResult("wait-35"));
    appStore.actions.setActivity({ ...waitAct, status: "done" });
    flush();
    appStore.actions.setCurrentSession({ ...appStore.state.currentSession!, status: "idle" });
    flush();

    expect(waitSpan!.getAttribute("data-status")).toBe("done");
    expect(screen.queryByTestId("thinking-indicator")?.textContent ?? "").not.toContain(TERMINAL_WAIT_DELIVERY_LABEL);
    flush();
    flush(() => vi.advanceTimersByTime(COMPOSER_STATUS_HIDE_SETTLE_MS));
    flush();
    await Promise.resolve();
    flush();
    expect(screen.queryByTestId("thinking-indicator")).toBeNull();
    expect(waitSpan!.querySelector(":scope > .den-transcript-disclosure-header")?.getAttribute("aria-label"))
      .toContain(", done,");
    const waitRowAfter = waitSpan!.querySelector<HTMLElement>("[data-tool-call-id='wait-35']")!;
    expect(waitRowAfter).not.toBeNull();
    expect(waitRowAfter.getAttribute("data-tool-part-id")).toBe(waitPartId);
    expect(waitRowAfter.getAttribute("data-status")).toBe("done");
    expect(cmdRow.getAttribute("data-status")).toBe("done");

    // Duplicate exit event after settlement does not reopen or alter state.
    applyBackgroundProcessEvent({
      session_id: INCIDENT_SESSION,
      process_id: INCIDENT_HANDLE,
      stream: "exit",
      end_offset: 14,
      running: false,
      exit_code: 0,
      termination_reason: "exited",
    });
    expect(screen.queryByTestId("thinking-indicator")).toBeNull();
    expect(waitSpan!.getAttribute("data-status")).toBe("done");
  });

  it("handles exit before wait registration, delivery before paint, foreign session/handles, and reconnect while pending", () => {
    // 1. Exit at 09:00:40 before wait registration at 09:01:24: no handoff shown until matching wait opens.
    const { appStore, container } = mountCoordinatorChat(backgroundCommandMessages());
    applyBackgroundProcessEvent({
      session_id: INCIDENT_SESSION,
      process_id: INCIDENT_HANDLE,
      stream: "exit",
      end_offset: 0,
      running: false,
      exit_code: 0,
      termination_reason: "exited",
    });
    expect(screen.getByTestId("thinking-indicator").textContent).not.toContain(TERMINAL_WAIT_DELIVERY_LABEL);
    flush();
    flush(() => vi.advanceTimersByTime(THINKING_LABEL_HOLD_MS));
    expect(screen.getByTestId("thinking-indicator").textContent).toBe("Thinking...");
    const firstSpan = container.querySelector<HTMLElement>("[data-testid='activity-span-card']")!;
    expect(firstSpan.getAttribute("data-status")).toBe("done");

    for (const msg of waitAssistantMessage("wait-after-exit", [INCIDENT_HANDLE])) {
      appStore.actions.upsertMessage(msg);
    }
    const waitAct: ActivityEvent = {
      ...waitRunningActivity("wait-after-exit"), kind: "awaiting_wake",
      wait_delivery: "report_pending", wait_triggers: ["process_done"], wait_handles: [INCIDENT_HANDLE],
    };
    appStore.actions.setActivity(waitAct);
    flush();
    const spans = [...container.querySelectorAll<HTMLElement>("[data-testid='activity-span-card']")];
    const activeWaitSpan = spans[spans.length - 1]!;
    expect(activeWaitSpan.getAttribute("data-status")).toBe("running");
    expect(activeWaitSpan.querySelector(".den-activity-span-name")?.textContent).toBe(TERMINAL_WAIT_DELIVERY_LABEL);
    expect(screen.getByTestId("thinking-indicator").textContent).toBe(`${TERMINAL_WAIT_DELIVERY_LABEL}...`);

    // 2. Reconnect while pending: clear mirror and rehydrate from authoritative process snapshot.
    resetBackgroundProcessStoreForTests();
    applyBackgroundProcessOutputs(INCIDENT_SESSION, [
      { process_id: INCIDENT_HANDLE, running: false, exit_code: 0, termination_reason: "exited", chunks: [] },
    ]);
    expect(activeWaitSpan.getAttribute("data-status")).toBe("running");
    expect(activeWaitSpan.querySelector(".den-activity-span-name")?.textContent).toBe(TERMINAL_WAIT_DELIVERY_LABEL);
    expect(screen.getByTestId("thinking-indicator").textContent).toBe(`${TERMINAL_WAIT_DELIVERY_LABEL}...`);

    appStore.actions.upsertMessage(waitSettledResult("wait-after-exit", 6));
    appStore.actions.setActivity({ ...waitAct, status: "done" });
    flush();
    expect(activeWaitSpan.getAttribute("data-status")).toBe("done");
    expect(screen.getByTestId("thinking-indicator").textContent).toBe("Thinking...");

    // 3. Unrelated handle or foreign session exit never claims pending delivery handoff.
    appStore.actions.upsertMessage({
      id: "assistant-foreign",
      role: "assistant",
      origin: "model",
      authority: "none",
      trust_tier: "trusted",
      content: "",
      ord: 8,
      seq: 8,
      created_at: "2026-11-23T17:09:00Z",
      tool_calls: [{ id: "wait-foreign", name: "wait", args: { conditions: [{ kind: "process_done", handles: ["foreign-handle"] }] } }],
    });
    const foreignAct = waitRunningActivity("wait-foreign");
    appStore.actions.setActivity(foreignAct);
    applyBackgroundProcessEvent({
      session_id: "another-session",
      process_id: "foreign-handle",
      stream: "exit",
      end_offset: 0,
      running: false,
      exit_code: 0,
    });
    expect(screen.getByTestId("thinking-indicator").textContent).not.toContain(TERMINAL_WAIT_DELIVERY_LABEL);
    flush();
    flush(() => vi.advanceTimersByTime(THINKING_LABEL_HOLD_MS));
    expect(screen.getByTestId("thinking-indicator").textContent).toBe("Waiting...");
    appStore.actions.upsertMessage({
      ...waitSettledResult("wait-foreign", 9),
      tool_result: { ...waitSettledResult("wait-foreign", 9).tool_result!, assistant_message_id: "assistant-foreign" },
    });
    appStore.actions.setActivity({ ...foreignAct, status: "done" });

    // 4. Delivery before next paint: wait call and its result arrive together.
    appStore.actions.upsertMessage({
      id: "assistant-instant",
      role: "assistant",
      origin: "model",
      authority: "none",
      trust_tier: "trusted",
      content: "",
      ord: 10,
      seq: 10,
      created_at: "2026-11-23T17:10:00Z",
      tool_calls: [{ id: "wait-instant", name: "wait", args: { conditions: [{ kind: "process_done", handles: [INCIDENT_HANDLE] }] } }],
    });
    appStore.actions.upsertMessage({
      ...waitSettledResult("wait-instant", 11),
      tool_result: { ...waitSettledResult("wait-instant", 11).tool_result!, assistant_message_id: "assistant-instant" },
    });
    flush();
    const finalSpans = [...container.querySelectorAll<HTMLElement>("[data-testid='activity-span-card']")];
    const instantSpan = finalSpans[finalSpans.length - 1]!;
    expect(instantSpan.getAttribute("data-status")).toBe("done");
    flush(() => openSpanCardIfClosed(instantSpan));
    expect(instantSpan.querySelector("[data-tool-call-id='wait-instant']")?.getAttribute("data-status")).toBe("done");
  });
});
