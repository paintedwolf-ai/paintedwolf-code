import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Message, Session } from "../../api/types.ts";
import {
  UNREAD_ABSENCE_MS,
  notePresentedRowInstant,
  presentedRowInstant,
  resetUnreadBoundariesForTests,
  unreadSince,
} from "../../attention/unread-boundary.ts";
import { buildTranscriptTimeRows } from "../../chat/transcript/presentation/transcript-time-rows.ts";
import type { DisplayTranscriptItem } from "../../chat/transcript/projection/transcript-item-model.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { createCalendarTimeFormat } from "../../time/calendar-time.ts";
import { useTranscriptProjectionModel } from "../transcript/useTranscriptProjectionModel.ts";
import { createShellAttention } from "./shell-attention.ts";

const seams = vi.hoisted(() => ({
  seen: vi.fn(),
  cancel: vi.fn(async () => undefined),
  focused: (() => true) as () => boolean,
}));

vi.mock("../../platform/connection/app-connection.ts", () => ({
  getLycaonClient: () => ({ markSessionSeen: seams.seen }),
}));
vi.mock("../../platform/desktop/notifications.ts", () => ({
  cancelNotificationsForSessions: seams.cancel,
}));
vi.mock("../../platform/windows/window-chrome.ts", () => ({
  windowFocused: () => seams.focused(),
}));

function makeMessage(id: string, seq: number, createdAt: string): Message {
  return {
    id,
    ord: seq,
    seq,
    role: seq % 2 === 1 ? "user" : "assistant",
    origin: seq % 2 === 1 ? "user" : "model",
    authority: seq % 2 === 1 ? "user" : "model",
    trust_tier: "trusted",
    content: `msg-${seq}`,
    created_at: createdAt,
  } as Message;
}

function makeSession(id: string, status: Session["status"], seenAt?: string): Session {
  return {
    id,
    project_id: "project",
    status,
    seen_at: seenAt,
  } as Session;
}

const settle = () => new Promise<void>((resolve) => setTimeout(resolve, 0));

afterEach(() => {
  vi.clearAllMocks();
  vi.restoreAllMocks();
  seams.focused = () => true;
  resetUnreadBoundariesForTests();
});

describe("createShellAttention", () => {
  it("produces no markSessionSeen or notification-cancel call during a streamed burst of messages", async () => {
    const [focused, setFocused] = createSignal(true);
    seams.focused = focused;

    const shell = createShellStore("connected");
    const appStore = createAppStore();
    const initialSession = makeSession("session-1", "busy", "2026-10-11T10:00:00Z");
    appStore.actions.setCurrentSession(initialSession);
    shell.commitStageScope({ projectId: "project", sessionId: "session-1" });
    seams.seen.mockResolvedValue(initialSession);

    const dispose = createRoot((d) => {
      createShellAttention({
        shell,
        appStore,
        projects: { state: { projects: [] } } as never,
        recents: { state: { recents: [] } } as never,
        attention: { index: () => new Map() } as never,
        presentedChat: () => ({ projectId: "project", sessionId: "session-1" }),
        workspaceMounted: () => true,
        conversationShown: () => true,
      });
      return d;
    });
    flush();
    await settle();

    // Becoming readable stamps once and cancels notifications once.
    expect(seams.seen).toHaveBeenCalledExactlyOnceWith("session-1");
    expect(seams.cancel).toHaveBeenCalledExactlyOnceWith(["session-1"]);
    seams.seen.mockClear();
    seams.cancel.mockClear();

    // Stream a burst of 25 messages while readable with unchanged status.
    appStore.actions.installTranscriptBaseline(
      "session-1",
      [makeMessage("m1", 1, "2026-10-11T10:00:01Z")],
      1,
    );
    for (let seq = 2; seq <= 25; seq++) {
      const ts = new Date(Date.parse("2026-10-11T10:00:00Z") + seq * 1_000).toISOString();
      appStore.actions.upsertMessage(makeMessage(`m${seq}`, seq, ts));
    }
    flush();
    await settle();

    expect(seams.seen).not.toHaveBeenCalled();
    expect(seams.cancel).not.toHaveBeenCalled();

    // Status change (turn finishes while readable) stamps and cancels notifications once.
    const finished = makeSession("session-1", "idle", "2026-10-11T10:00:30Z");
    seams.seen.mockResolvedValue(finished);
    appStore.actions.setCurrentSession(finished);
    flush();
    await settle();
    expect(seams.seen).toHaveBeenCalledExactlyOnceWith("session-1");
    expect(seams.cancel).toHaveBeenCalledExactlyOnceWith(["session-1"]);

    // Leaving focus then finishing does not stamp or cancel while unfocused,
    // and returning to the idle chat stamps and cancels notifications again.
    seams.seen.mockClear();
    seams.cancel.mockClear();
    setFocused(false);
    flush();
    appStore.actions.setCurrentSession(makeSession("session-1", "busy", "2026-10-11T10:00:30Z"));
    flush();
    appStore.actions.setCurrentSession(makeSession("session-1", "idle", "2026-10-11T10:00:30Z"));
    flush();
    await settle();
    expect(seams.seen).not.toHaveBeenCalled();
    expect(seams.cancel).not.toHaveBeenCalled();

    setFocused(true);
    flush();
    await settle();
    expect(seams.seen).toHaveBeenCalledExactlyOnceWith("session-1");
    expect(seams.cancel).toHaveBeenCalledExactlyOnceWith(["session-1"]);

    dispose();
  });

  it("advances local read-through from transcript presentation without stamping and preserves the visit boundary", async () => {
    const t0 = Date.parse("2026-10-11T10:00:00Z");
    let now = t0;
    vi.spyOn(Date, "now").mockImplementation(() => now);

    const [focused, setFocused] = createSignal(true);
    seams.focused = focused;

    const shell = createShellStore("connected");
    const appStore = createAppStore();
    const session = makeSession("session-2", "busy", new Date(t0).toISOString());
    appStore.actions.setCurrentSession(session);
    shell.commitStageScope({ projectId: "project", sessionId: "session-2" });
    seams.seen.mockResolvedValue(session);

    const dispose = createRoot((d) => {
      createShellAttention({
        shell,
        appStore,
        projects: { state: { projects: [] } } as never,
        recents: { state: { recents: [] } } as never,
        attention: { index: () => new Map() } as never,
        presentedChat: () => ({ projectId: "project", sessionId: "session-2" }),
        workspaceMounted: () => true,
        conversationShown: () => true,
      });
      useTranscriptProjectionModel({
        layout: () => "chat",
        messages: () => appStore.state.messages,
        pendingSends: () => undefined,
        sessionId: () => "session-2",
        projectId: () => "project",
        workers: () => [],
        workerTranscripts: () => undefined,
        transcriptItems: () => undefined,
        transcriptSpans: () => undefined,
        visibleTurnActive: () => false,
        turnClocks: () => ({}),
        turnLoads: () => ({}),
        hasMoreBefore: () => false,
        checkpointAppStore: () => undefined,
        exploreContext: () => undefined,
        hasMessageActions: () => false,
        hasWalkClient: () => false,
        disclosureOpen: () => false,
        rowMetrics: () => null,
        rowGeometry: () => undefined,
      });
      return d;
    });
    flush();
    await settle();

    expect(seams.seen).toHaveBeenCalledOnce();
    seams.seen.mockClear();

    // Rows stream in while readable up to t0 + 3m (no status change, so seen_at stays t0).
    const tRead1 = t0 + 60_000;
    const tRead2 = t0 + 180_000;
    appStore.actions.installTranscriptBaseline(
      "session-2",
      [makeMessage("r1", 1, new Date(tRead1).toISOString())],
      1,
    );
    appStore.actions.upsertMessage(makeMessage("r2", 2, new Date(tRead2).toISOString()));
    flush();
    await settle();
    expect(seams.seen).not.toHaveBeenCalled();

    // Returning within UNREAD_ABSENCE_MS of tRead2 (even though > UNREAD_ABSENCE_MS
    // after seen_at t0) draws no line because the absence test uses read-through.
    setFocused(false);
    flush();
    now = tRead2 + UNREAD_ABSENCE_MS - 1;
    setFocused(true);
    flush();
    expect(unreadSince("session-2")).toBeNull();

    // Leave again; another row arrives while not readable.
    setFocused(false);
    flush();
    const tUnread = t0 + 240_000;
    appStore.actions.upsertMessage(makeMessage("r3", 3, new Date(tUnread).toISOString()));
    flush();

    // Return after UNREAD_ABSENCE_MS from tRead2: boundary is tRead2 (not t0), and r3 is unread.
    now = tRead2 + UNREAD_ABSENCE_MS;
    setFocused(true);
    flush();
    expect(unreadSince("session-2")).toBe(tRead2);
    expect(tUnread).toBeGreaterThan(unreadSince("session-2")!);

    // New rows arriving during this visit must preserve the currently captured visit boundary.
    const tDuringVisit = tRead2 + UNREAD_ABSENCE_MS + 10_000;
    appStore.actions.upsertMessage(makeMessage("r4", 4, new Date(tDuringVisit).toISOString()));
    flush();
    expect(unreadSince("session-2")).toBe(tRead2);

    // On a subsequent visit after another absence, read-through reflects r4.
    setFocused(false);
    flush();
    now = tDuringVisit + UNREAD_ABSENCE_MS;
    setFocused(true);
    flush();
    expect(unreadSince("session-2")).toBe(tDuringVisit);

    dispose();
  });

  it("uses the grouped row's lowest-ordinal anchor so a later unread row between nonmonotonic timestamps stays unread", async () => {
    const calendar = createCalendarTimeFormat({ locale: "en-US", timeZone: "America/Los_Angeles" });
    const tSeen = Date.parse("2026-10-11T09:59:00Z");
    const tAnchor = Date.parse("2026-10-11T10:00:00Z");
    const tBetween = Date.parse("2026-10-11T10:01:00Z");
    const tLaterMember = Date.parse("2026-10-11T10:02:00Z");
    const tAfterReturn = Date.parse("2026-10-11T10:06:00Z");
    let now = tAnchor;
    vi.spyOn(Date, "now").mockImplementation(() => now);

    const [focused, setFocused] = createSignal(true);
    seams.focused = focused;

    const shell = createShellStore("connected");
    const appStore = createAppStore();
    const session = makeSession("session-3", "busy", new Date(tSeen).toISOString());
    appStore.actions.setCurrentSession(session);
    shell.commitStageScope({ projectId: "project", sessionId: "session-3" });
    seams.seen.mockResolvedValue(session);

    const dispose = createRoot((d) => {
      createShellAttention({
        shell,
        appStore,
        projects: { state: { projects: [] } } as never,
        recents: { state: { recents: [] } } as never,
        attention: { index: () => new Map() } as never,
        presentedChat: () => ({ projectId: "project", sessionId: "session-3" }),
        workspaceMounted: () => true,
        conversationShown: () => true,
      });
      return d;
    });
    flush();
    await settle();

    // Grouped row whose lowest-ordinal message is at 10:00 and later member is at 10:02.
    const m1 = makeMessage("g-m1", 1, new Date(tAnchor).toISOString());
    const m2 = makeMessage("g-m2", 2, new Date(tLaterMember).toISOString());
    const groupedRow: DisplayTranscriptItem = {
      kind: "activity_group",
      key: "group:g-m1",
      anchorMessageId: m1.id,
      entries: [
        { kind: "tool", part: { messageId: m1.id, assistantMessageId: m1.id } as never },
        { kind: "tool", part: { messageId: m2.id, assistantMessageId: m2.id } as never },
      ],
      approvals: [],
      folds: [],
    } as unknown as DisplayTranscriptItem;

    const visit1 = buildTranscriptTimeRows([groupedRow], {
      messageById: new Map([[m1.id, m1], [m2.id, m2]]),
      turnClocks: {},
      dayKey: calendar.dayKey,
    });
    expect(visit1.newestRowAnchorAt).toBe(tAnchor);

    // Publish the presented row anchor while readable.
    notePresentedRowInstant("session-3", visit1.newestRowAnchorAt);
    flush();

    // User leaves; a later row arrives with a nonmonotonic timestamp (10:01) between 10:00 and 10:02.
    setFocused(false);
    flush();
    const m3 = makeMessage("u-m3", 3, new Date(tBetween).toISOString());
    const unreadRow: DisplayTranscriptItem = { kind: "assistant", key: m3.id, text: m3.content };
    const whileAway = buildTranscriptTimeRows([groupedRow, unreadRow], {
      messageById: new Map([[m1.id, m1], [m2.id, m2], [m3.id, m3]]),
      turnClocks: {},
      dayKey: calendar.dayKey,
    });
    expect(whileAway.newestRowAnchorAt).toBe(tBetween);
    notePresentedRowInstant("session-3", whileAway.newestRowAnchorAt);
    flush();

    // User returns after absence: boundary must be tAnchor (10:00), NOT tLaterMember (10:02),
    // so m3 (10:01) is placed on the unread side.
    now = tAnchor + UNREAD_ABSENCE_MS;
    setFocused(true);
    flush();
    const captured = unreadSince("session-3");
    expect(captured).toBe(tAnchor);

    const visit2 = buildTranscriptTimeRows([groupedRow, unreadRow], {
      messageById: new Map([[m1.id, m1], [m2.id, m2], [m3.id, m3]]),
      turnClocks: {},
      unreadSince: captured,
      dayKey: calendar.dayKey,
    });
    const markerIdx = visit2.items.findIndex((item) => item.kind === "unread_marker");
    const groupIdx = visit2.items.findIndex((item) => item.key === groupedRow.key);
    const unreadIdx = visit2.items.findIndex((item) => item.key === m3.id);
    expect(markerIdx).toBeGreaterThan(groupIdx);
    expect(markerIdx).toBeLessThan(unreadIdx);

    // Another row arrives while reading in Visit 2: currently captured visit boundary stays at tAnchor.
    notePresentedRowInstant("session-3", tAfterReturn);
    flush();
    expect(unreadSince("session-3")).toBe(tAnchor);

    dispose();
  });

  it("clears presented row anchors on unmount or session switch and ignores non-chat layouts", () => {
    const t1 = Date.parse("2026-10-11T10:00:00Z");
    const t2 = Date.parse("2026-10-11T10:05:00Z");
    const [sessionId, setSessionId] = createSignal<string | null>("session-a");
    const [messages, setMessages] = createSignal<Message[]>([
      makeMessage("m1", 1, new Date(t1).toISOString()),
    ]);

    const disposeChat = createRoot((d) => {
      useTranscriptProjectionModel({
        layout: () => "chat",
        messages,
        pendingSends: () => undefined,
        sessionId,
        projectId: () => "project",
        workers: () => [],
        workerTranscripts: () => undefined,
        transcriptItems: () => undefined,
        transcriptSpans: () => undefined,
        visibleTurnActive: () => false,
        turnClocks: () => ({}),
        turnLoads: () => ({}),
        hasMoreBefore: () => false,
        checkpointAppStore: () => undefined,
        exploreContext: () => undefined,
        hasMessageActions: () => false,
        hasWalkClient: () => false,
        disclosureOpen: () => false,
        rowMetrics: () => null,
        rowGeometry: () => undefined,
      });
      return d;
    });
    flush();
    expect(presentedRowInstant("session-a")).toBe(t1);

    // A worker layout for the same session ID must not clobber the chat's presented row anchor.
    const disposeWorker = createRoot((d) => {
      useTranscriptProjectionModel({
        layout: () => "worker",
        messages: () => [],
        pendingSends: () => undefined,
        sessionId: () => "session-a",
        projectId: () => "project",
        workers: () => [],
        workerTranscripts: () => undefined,
        transcriptItems: () => undefined,
        transcriptSpans: () => undefined,
        visibleTurnActive: () => false,
        turnClocks: () => ({}),
        turnLoads: () => ({}),
        hasMoreBefore: () => false,
        checkpointAppStore: () => undefined,
        exploreContext: () => undefined,
        hasMessageActions: () => false,
        hasWalkClient: () => false,
        disclosureOpen: () => false,
        rowMetrics: () => null,
        rowGeometry: () => undefined,
      });
      return d;
    });
    flush();
    expect(presentedRowInstant("session-a")).toBe(t1);
    disposeWorker();
    expect(presentedRowInstant("session-a")).toBe(t1);

    // Switching sessions clears the previous session's presented anchor.
    setSessionId("session-b");
    setMessages([makeMessage("m2", 1, new Date(t2).toISOString())]);
    flush();
    expect(presentedRowInstant("session-a")).toBeNull();
    expect(presentedRowInstant("session-b")).toBe(t2);

    // Unmounting clears the active session's presented anchor so stale rows cannot leak.
    disposeChat();
    expect(presentedRowInstant("session-b")).toBeNull();
  });

  it("ignores previous-session status changes while a newly active session is readable", async () => {
    const [presented, setPresented] = createSignal({ projectId: "project", sessionId: "session-a" });
    const shell = createShellStore("connected");
    const appStore = createAppStore();
    const sessionA = makeSession("session-a", "busy", "2026-10-11T10:00:00Z");
    appStore.actions.setCurrentSession(sessionA);
    shell.commitStageScope({ projectId: "project", sessionId: "session-a" });
    seams.seen.mockResolvedValue(sessionA);

    const dispose = createRoot((d) => {
      createShellAttention({
        shell,
        appStore,
        projects: { state: { projects: [] } } as never,
        recents: { state: { recents: [] } } as never,
        attention: { index: () => new Map() } as never,
        presentedChat: presented,
        workspaceMounted: () => true,
        conversationShown: () => true,
      });
      return d;
    });
    flush();
    await settle();
    expect(seams.seen).toHaveBeenCalledExactlyOnceWith("session-a");
    seams.seen.mockClear();

    // Switch presentedChat to session-b before appStore.currentSession catches up.
    const sessionB = makeSession("session-b", "idle", "2026-10-11T10:00:00Z");
    seams.seen.mockResolvedValue(sessionB);
    setPresented({ projectId: "project", sessionId: "session-b" });
    flush();
    await settle();
    expect(seams.seen).toHaveBeenCalledExactlyOnceWith("session-b");
    seams.seen.mockClear();

    // A status change on the previous session (session-a) must not re-stamp session-b.
    appStore.actions.setCurrentSession(makeSession("session-a", "idle", "2026-10-11T10:00:00Z"));
    flush();
    await settle();
    expect(seams.seen).not.toHaveBeenCalled();

    dispose();
  });
});
