import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Message, Session } from "../../api/types.ts";
import {
  UNREAD_ABSENCE_MS,
  resetUnreadBoundariesForTests,
  unreadSince,
} from "../../attention/unread-boundary.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createShellStore } from "../../store/shell-store.ts";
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

    // Leaving focus then finishing does not stamp or cancel.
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

    dispose();
  });

  it("advances the local unread boundary with streamed rows on screen without stamping", async () => {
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

    // User leaves. Returning within UNREAD_ABSENCE_MS of tRead2 (even though > UNREAD_ABSENCE_MS
    // after seen_at t0) draws no line because the absence test uses the read-through instant.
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

    dispose();
  });
});
