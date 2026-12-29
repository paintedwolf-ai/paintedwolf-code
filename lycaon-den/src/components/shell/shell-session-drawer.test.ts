import { createRoot, createSignal, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { createAppStore } from "../../store/app-state.ts";
import { createShellSessionDrawer } from "./shell-session-drawer.ts";

function drawer(
  initial: { projectId: string; sessionId: string } | null = { projectId: "p", sessionId: "s1" },
  recentsList: Array<{ projectId: string; sessionId: string; title: string }> = [],
) {
  const [chat, setChat] = createSignal(initial);
  const appStore = createAppStore();
  const revealConversation = vi.fn(async () => true);
  const resumeSession = vi.fn(async (row: { projectId: string; sessionId: string }) => {
    setChat({ projectId: row.projectId, sessionId: row.sessionId });
  });
  const navigateFromSearch = vi.fn(async () => undefined);
  const revealFromSearch = vi.fn();
  let dispose!: () => void;
  const value = createRoot((d) => {
    dispose = d;
    const created = createShellSessionDrawer({
      appStore,
      recents: { state: { recents: recentsList } } as never,
      activeChat: chat,
      revealConversation,
      resumeSession: resumeSession as never,
      navigateFromSearch: navigateFromSearch as never,
      revealFromSearch,
    });
    created.observeActiveChat();
    return created;
  });
  flush();
  return { value, appStore, setChat, revealConversation, resumeSession, navigateFromSearch, revealFromSearch, dispose };
}

describe("session drawer", () => {
  it("shows one thing at a time: the worklog or a worker", () => {
    const { value, appStore, dispose } = drawer();
    appStore.actions.setWorkers([
      { label: "implementer", id: "w-default", parent_session_id: "s1", project_id: "p", agent_type: "implementer", status: "running", created_at: "2026-01-01T00:00:00Z" },
    ]);
    expect(value.drawerContent()).toBeNull();
    flush(() => value.openWorklog());
    expect(value.worklogOpen()).toBe(true);
    flush(() => value.openWorkers());
    expect(value.drawerContent()).toBe("worker");
    expect(value.selectedWorkerId()).toBe("w-default");
    flush(() => value.openWorkers("w1", { scrollTo: "evidence" }));
    expect(value.workerDrawerFocus()).toBe("evidence");
    flush(() => value.acknowledgeDrawerFocus());
    expect(value.workerDrawerFocus()).toBeNull();
    flush(() => value.closeDrawer());
    expect(value.drawerContent()).toBeNull();
    dispose();
  });

  it("stays closed without a session and closes when the session changes", async () => {
    const none = drawer(null);
    none.value.openWorklog();
    none.value.openWorkers("w1");
    expect(none.value.drawerContent()).toBeNull();
    none.dispose();

    const { value, setChat, dispose } = drawer();
    flush(() => value.openWorklog());
    flush(() => setChat({ projectId: "p", sessionId: "s1" }));
    expect(value.worklogOpen()).toBe(true);
    flush(() => setChat({ projectId: "p", sessionId: "s2" }));
    expect(value.drawerContent()).toBeNull();
    dispose();
  });

  it("resumes direct recent sessions and worker child notifications", async () => {
    const { value, appStore, resumeSession, dispose } = drawer(
      { projectId: "p", sessionId: "s1" },
      [{ projectId: "p", sessionId: "s-direct", title: "Direct" }],
    );
    value.openNotificationSession("  ");
    expect(resumeSession).not.toHaveBeenCalled();

    value.openNotificationSession("s-direct");
    expect(resumeSession).toHaveBeenCalledWith({ projectId: "p", sessionId: "s-direct", title: "Direct" });

    appStore.actions.setWorkers([
      {
        label: "implementer",
        id: "job-child",
        child_session_id: "child-sess",
        parent_session_id: "s-parent",
        project_id: "p",
        agent_type: "implementer",
        status: "complete",
        created_at: "2026-01-01T00:00:00Z",
      },
    ]);
    value.openNotificationSession("child-sess");
    await vi.waitFor(() => expect(value.drawerContent()).toBe("worker"));
    expect(value.selectedWorkerId()).toBe("job-child");
    dispose();
  });

  it("does not open a notification worker drawer if the user moved to another chat", async () => {
    let finishResume!: () => void;
    const { value, appStore, setChat, resumeSession, dispose } = drawer(
      { projectId: "p", sessionId: "s1" },
    );
    resumeSession.mockImplementationOnce(
      () => new Promise<void>((resolve) => { finishResume = resolve; }),
    );
    appStore.actions.setWorkers([
      {
        label: "implementer",
        id: "job-child",
        child_session_id: "child-sess",
        parent_session_id: "s-parent",
        project_id: "p",
        agent_type: "implementer",
        status: "complete",
        created_at: "2026-01-01T00:00:00Z",
      },
    ]);

    value.openNotificationSession("child-sess");
    flush(() => setChat({ projectId: "p", sessionId: "s-other" }));
    finishResume();
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();

    expect(value.drawerContent()).toBeNull();
    expect(value.selectedWorkerId()).toBeNull();
    dispose();
  });

  it("reveals transcript anchors and opens worker drawers on search navigation", async () => {
    const { value, appStore, navigateFromSearch, revealFromSearch, dispose } = drawer({
      projectId: "p",
      sessionId: "s1",
    });
    value.revealInTranscript(null, { sessionId: "s1" } as never);
    expect(navigateFromSearch).not.toHaveBeenCalled();

    value.revealInTranscript("p", {
      sessionId: "s1",
      checkpointId: "cp-missing",
      anchor: { messageId: "m1" } as never,
    });
    await vi.waitFor(() => expect(revealFromSearch).toHaveBeenCalled());

    appStore.actions.setWorkers([
      {
        label: "implementer",
        id: "w-search",
        parent_session_id: "s1",
        project_id: "p",
        agent_type: "implementer",
        status: "running",
        created_at: "2026-01-01T00:00:00Z",
      },
    ]);
    value.revealInTranscript("p", {
      sessionId: "s1",
      workerId: "w-search",
    } as never);
    await vi.waitFor(() => expect(value.workersOpen()).toBe(true));
    expect(value.selectedWorkerId()).toBe("w-search");
    dispose();
  });

  it("suppresses worker drawer on denied notification navigation and opens on admitted navigation", async () => {
    const appStore = createAppStore();
    appStore.actions.setWorkers([
      {
        label: "implementer",
        id: "w-notif",
        child_session_id: "child-notif",
        parent_session_id: "s-target",
        project_id: "p2",
        agent_type: "implementer",
        status: "running",
        created_at: "2026-01-01T00:00:00Z",
      },
    ]);
    let currentChat: { projectId: string; sessionId: string } | null = {
      projectId: "p1",
      sessionId: "s-other",
    };
    const resumeSession = vi.fn(async () => false);
    const { value, dispose } = createRoot((d) => ({
      dispose: d,
      value: createShellSessionDrawer({
        appStore,
        recents: { state: { recents: [] } } as never,
        activeChat: () => currentChat,
        revealConversation: vi.fn(async () => true),
        resumeSession,
        navigateFromSearch: vi.fn(async () => undefined),
        revealFromSearch: vi.fn(),
      }),
    }));
    try {
      value.openNotificationSession("child-notif");
      await new Promise((r) => setTimeout(r, 0));
      expect(value.workersOpen()).toBe(false);

      // Current-intent positive control: admitted resume activates parent session and opens worker drawer
      resumeSession.mockImplementationOnce(async () => {
        currentChat = { projectId: "p2", sessionId: "s-target" };
        return true;
      });
      value.openNotificationSession("child-notif");
      await new Promise((r) => setTimeout(r, 0));
      expect(value.workersOpen()).toBe(true);
      expect(value.selectedWorkerId()).toBe("w-notif");
    } finally {
      dispose();
    }
  });
});
