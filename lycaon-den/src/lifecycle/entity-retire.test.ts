// @vitest-environment jsdom
import { createRoot } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createNoticeStore } from "../notices/notice-store.ts";
import { createAttentionStore } from "../store/attention-store.ts";
import { createRecentsStore } from "../store/recents-store.ts";
import { createAppStore } from "../store/app-state.ts";
import { createTranscriptViewportController } from "../chat/stream/transcript-viewport.tsx";
import {
  clearComposerDraft,
  composerDraftForSession,
  resetComposerDraftsForTests,
  setComposerDraft,
} from "../chat/composer/composer-drafts.ts";
import {
  resetUnfinishedRewindsForTests,
  setUnfinishedRewind,
  unfinishedRewindForSession,
} from "../chat/recovery/session-recovery.ts";
import { createEntityRetire } from "./entity-retire.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "../files/documents/project-files-buffer-lifecycle.ts";
import { projectFilesState } from "../files/documents/files-buffer-state.ts";

vi.mock("../platform/desktop/notifications.ts", () => ({
  cancelNotificationsForSessions: vi.fn(async () => undefined),
}));
vi.mock("../ui/paged-view/source-view-session.ts", () => ({
  endSourceViewsForChat: vi.fn(),
}));

import { cancelNotificationsForSessions } from "../platform/desktop/notifications.ts";
import { endSourceViewsForChat } from "../ui/paged-view/source-view-session.ts";
import { EMPTY_APP_STATE_V1 } from "../../shared/app-state-types.ts";
import { getAppStateSnapshot, resetAppStateSnapshotForTests } from "../store/app-state-snapshot.ts";
import { persistTranscriptViewportSnapshot } from "../chat/stream/transcript-viewport-state.ts";

describe("entity retire", () => {
  afterEach(() => {
    resetComposerDraftsForTests();
    resetProjectFilesForTests();
    resetAppStateSnapshotForTests({ ...EMPTY_APP_STATE_V1 });
    vi.mocked(cancelNotificationsForSessions).mockClear();
    vi.mocked(endSourceViewsForChat).mockClear();
  });

  it("forgets everything Den keeps for a deleted chat, and nothing of its neighbours", async () => {
    const notices = createNoticeStore();
    const { bus } = attentionBus();
    const attention = createAttentionStore(() => null, bus);
    const recents = createRecentsStore();
    await recents.replaceRecents([
      { projectId: "p1", sessionId: "gone", title: "deleted" },
      { projectId: "p1", sessionId: "kept", title: "open" },
    ]);
    persistTranscriptViewportSnapshot("gone", { openKeys: [] });
    persistTranscriptViewportSnapshot("kept", { openKeys: [] });

    createEntityRetire({ notices, attention, recents }).session({ projectId: "p1", sessionId: "gone" });
    await Promise.resolve();

    expect(recents.state.recents.map((row) => row.sessionId)).toEqual(["kept"]);
    expect(Object.keys(getAppStateSnapshot().transcriptViewport?.byWindow.main?.bySession ?? {})).toEqual(["kept"]);
    expect(endSourceViewsForChat).toHaveBeenCalledWith("gone");
    expect(endSourceViewsForChat).not.toHaveBeenCalledWith("kept");
  });

  it("retires session-scoped notices, attention, drafts, and OS notifications", () => {
    const notices = createNoticeStore();
    notices.publish({ title: "failed", message: "x" }, {
      kind: "session",
      projectId: "p1",
      sessionId: "s1",
    });
    const { bus } = attentionBus();
    const attention = createAttentionStore(() => null, bus);
    attention.apply({
      rows: [
        {
          session_id: "s1",
          project_id: "p1",
          class: "needs_you",
          reason: "checkpoint",
          since_at: "2026-07-27T12:00:00Z",
        },
      ],
    });
    const recents = createRecentsStore();
    setComposerDraft("s1", "half typed");

    createEntityRetire({ notices, attention, recents }).session(
      { projectId: "p1", sessionId: "s1" },
      { confirmedDeletion: true },
    );

    expect(notices.index().size).toBe(0);
    expect(attention.state.rows).toEqual([]);
    expect(composerDraftForSession("s1")).toBe("");
    expect(cancelNotificationsForSessions).toHaveBeenCalledWith(["s1"]);
  });

  it("retires every projection keyed by a deleted project", async () => {
    const notices = createNoticeStore();
    notices.publish({ title: "failed", message: "x" }, {
      kind: "session",
      projectId: "p1",
      sessionId: "s1",
    });
    const { bus } = attentionBus();
    const attention = createAttentionStore(() => null, bus);
    attention.apply({
      rows: [
        {
          session_id: "s1",
          project_id: "p1",
          class: "needs_you",
          reason: "ask",
          since_at: "2026-07-27T12:00:00Z",
        },
        {
          session_id: "keep",
          project_id: "p2",
          class: "running",
          reason: "turn_running",
          since_at: "2026-07-27T12:00:00Z",
        },
      ],
    });
    const recents = createRecentsStore();
    await recents.replaceRecents([
      { projectId: "p1", sessionId: "s1", title: "scratch" },
    ]);
    setComposerDraft("s1", "draft");
    setComposerDraft("keep", "other");
    openFilesBuffer("p1", { intent: "permanent", rootId: "removed-root", rootLabel: "removed", path: "file.ts" });
    const keptBuffer = openFilesBuffer("p2", { intent: "permanent", rootId: "keep-root", rootLabel: "keep", path: "file.ts" });

    createEntityRetire({ notices, attention, recents }).project("p1");

    expect(notices.index().size).toBe(0);
    expect(attention.state.rows.map((r) => r.session_id)).toEqual(["keep"]);
    expect(composerDraftForSession("s1")).toBe("");
    expect(composerDraftForSession("keep")).toBe("other");
    expect(projectFilesState("p1").order).toEqual([]);
    expect(projectFilesState("p2").order).toEqual([keptBuffer]);
    expect(cancelNotificationsForSessions).toHaveBeenCalledWith(["s1"]);
    clearComposerDraft("keep");
  });

  it("forgets saved scroll positions for project chats no longer in recents", async () => {
    const notices = createNoticeStore();
    const { bus } = attentionBus();
    const attention = createAttentionStore(() => null, bus);
    const recents = createRecentsStore();
    await recents.replaceRecents([
      { projectId: "p2", sessionId: "other-chat", title: "active other project" },
    ]);

    persistTranscriptViewportSnapshot("old-p1-chat", {
      projectId: "p1",
      position: { rowKey: "row-42", rowOffsetPx: 120 },
      openKeys: [],
    });
    persistTranscriptViewportSnapshot("other-chat", {
      projectId: "p2",
      position: { rowKey: "row-7", rowOffsetPx: 12 },
      openKeys: [],
    });

    createEntityRetire({ notices, attention, recents }).project("p1");
    await Promise.resolve();

    expect(
      Object.keys(getAppStateSnapshot().transcriptViewport?.byWindow.main?.bySession ?? {}),
    ).toEqual(["other-chat"]);
  });

  it("does not re-save a mounted chat viewport when closing after project or chat retirement", async () => {
    const notices = createNoticeStore();
    const { bus } = attentionBus();
    const attention = createAttentionStore(() => null, bus);
    const recents = createRecentsStore();
    const retire = createEntityRetire({ notices, attention, recents });

    const mountOpenChat = (projectId: string, sessionId: string) => {
      const stream = document.createElement("div");
      document.body.appendChild(stream);
      let controller!: ReturnType<typeof createTranscriptViewportController>;
      let appStore!: ReturnType<typeof createAppStore>;
      const dispose = createRoot((d) => {
        appStore = createAppStore();
        controller = createTranscriptViewportController({
          projectId: () => projectId,
          sessionId: () => sessionId,
        });
        return d;
      });
      controller.attachStream(stream);
      controller.activateSession(sessionId);
      const unbind = controller.bindRuntime({
        client: () => undefined,
        appStore,
        sessionId: () => sessionId,
        tabOpen: () => false,
        panelRetracted: () => false,
        panelHeightPx: () => 0,
        onPanelRetractedChange: () => {},
      });
      controller.saveSession();
      return () => {
        unbind();
        dispose();
        stream.remove();
      };
    };

    // 1. Delete project while one of its chats is open, then close the view.
    const closeProjectChat = mountOpenChat("p1", "open-p1-chat");
    const closeOtherProjectChat = mountOpenChat("p2", "open-p2-chat");
    await Promise.resolve();
    expect(getAppStateSnapshot().transcriptViewport?.byWindow.main?.bySession["open-p1-chat"]?.projectId).toBe("p1");

    retire.project("p1");
    closeProjectChat();
    await Promise.resolve();

    const afterProjectDelete = getAppStateSnapshot().transcriptViewport?.byWindow.main?.bySession ?? {};
    expect(afterProjectDelete["open-p1-chat"]).toBeUndefined();
    expect(Object.values(afterProjectDelete).some((s) => s.projectId === "p1")).toBe(false);
    expect(afterProjectDelete["open-p2-chat"]).toBeDefined();

    // 2. Delete a single chat while its view is open, then close the view.
    retire.session({ projectId: "p2", sessionId: "open-p2-chat" });
    closeOtherProjectChat();
    await Promise.resolve();

    expect(
      getAppStateSnapshot().transcriptViewport?.byWindow.main?.bySession["open-p2-chat"],
    ).toBeUndefined();
  });

  it("clears unfinished rewind records when a chat or its project is deleted", () => {
    resetUnfinishedRewindsForTests();
    const retire = createEntityRetire({
      notices: { clearSession: vi.fn(), clearProject: vi.fn() } as never,
      attention: { state: { rows: [] }, dropSession: vi.fn(), dropProject: vi.fn() } as never,
      recents: { state: { recents: [] }, removeRecent: vi.fn().mockResolvedValue(undefined) } as never,
    });

    const target = { operationId: "op-1", action: "rewind" as const, messageId: "m1", text: "ask" };
    setUnfinishedRewind({
      phase: "pending_host",
      projectId: "p1",
      sessionId: "s-del",
      target,
      planDigest: "d1",
      running: false,
      dialogOpen: true,
      error: "network drop",
    });
    setUnfinishedRewind({
      phase: "pending_host",
      projectId: "p2",
      sessionId: "s-proj-del",
      target,
      planDigest: "d2",
      running: false,
      dialogOpen: false,
      error: "network drop",
    });

    retire.session({ projectId: "p1", sessionId: "s-del" }, { confirmedDeletion: true });
    expect(unfinishedRewindForSession("s-del")).toBeNull();
    expect(unfinishedRewindForSession("s-proj-del")).not.toBeNull();

    retire.project("p2");
    expect(unfinishedRewindForSession("s-proj-del")).toBeNull();
    resetUnfinishedRewindsForTests();
  });
});

function attentionBus() {
  const listeners = new Set<(v: { rows: never[] }) => void>();
  return {
    bus: {
      onAttentionEvent: (cb: (v: { rows: never[] }) => void) => {
        listeners.add(cb);
        return () => listeners.delete(cb);
      },
    },
  };
}
