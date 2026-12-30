import { createRoot, createSignal, flush } from "solid-js";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createShellSessionDrawer } from "./shell-session-drawer.ts";

const connectionMocks = vi.hoisted(() => ({
  getSession: vi.fn(),
  listWorkers: vi.fn(),
  publishNotice: vi.fn(),
  reportError: vi.fn(),
  connected: true,
}));

vi.mock("../../platform/connection/app-connection.ts", () => ({
  getLycaonClient: () =>
    connectionMocks.connected
      ? { getSession: connectionMocks.getSession, listWorkers: connectionMocks.listWorkers }
      : null,
  noticeReporterFor: () => ({
    publish: connectionMocks.publishNotice,
    reportError: connectionMocks.reportError,
  }),
}));

beforeEach(() => {
  connectionMocks.getSession.mockReset();
  connectionMocks.listWorkers.mockReset();
  connectionMocks.listWorkers.mockResolvedValue([]);
  connectionMocks.publishNotice.mockReset();
  connectionMocks.reportError.mockReset();
  connectionMocks.connected = true;
});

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
  const navigateFromSearch = vi.fn(async () => true);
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
        navigateFromSearch: vi.fn(async () => true),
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

  it("looks up an older chat not in recents by id and opens it", async () => {
    connectionMocks.getSession.mockResolvedValueOnce({
      id: "s-old",
      project_id: "p-old",
      title: "Older chat",
    });
    const { value, revealConversation, resumeSession, dispose } = drawer(
      { projectId: "p", sessionId: "s1" },
      [{ projectId: "p", sessionId: "s1", title: "Current" }],
    );
    try {
      value.openNotificationSession("s-old");
      await vi.waitFor(() =>
        expect(resumeSession).toHaveBeenCalledWith({
          projectId: "p-old",
          sessionId: "s-old",
          title: "Older chat",
        }),
      );
      expect(connectionMocks.getSession).toHaveBeenCalledWith("s-old");
      expect(revealConversation).toHaveBeenCalledTimes(1);
      expect(connectionMocks.publishNotice).not.toHaveBeenCalled();
    } finally {
      dispose();
    }
  });

  it("reports when a notification points to a deleted chat", async () => {
    connectionMocks.getSession.mockRejectedValueOnce(
      new LycaonApiError("session not found", 404, API_ERROR_CODE.SESSION_NOT_FOUND),
    );
    const { value, revealConversation, resumeSession, dispose } = drawer(
      { projectId: "p", sessionId: "s1" },
      [],
    );
    try {
      value.openNotificationSession("s-deleted");
      await vi.waitFor(() =>
        expect(connectionMocks.publishNotice).toHaveBeenCalledTimes(1),
      );
      expect(connectionMocks.publishNotice).toHaveBeenCalledWith(
        expect.objectContaining({
          code: API_ERROR_CODE.SESSION_NOT_FOUND,
        }),
      );
      expect(revealConversation).not.toHaveBeenCalled();
      expect(resumeSession).not.toHaveBeenCalled();
    } finally {
      dispose();
    }
  });

  it("ignores a late host lookup result or missing-chat error when the user moves on", async () => {
    let resolveLookup!: (session: { id: string; project_id: string; title: string }) => void;
    let rejectDeleted!: (err: unknown) => void;
    connectionMocks.getSession
      .mockImplementationOnce(
        () => new Promise((resolve) => { resolveLookup = resolve; }),
      )
      .mockImplementationOnce(
        () => new Promise((_, reject) => { rejectDeleted = reject; }),
      );
    const { value, setChat, revealConversation, resumeSession, dispose } = drawer(
      { projectId: "p", sessionId: "s1" },
      [],
    );
    try {
      value.openNotificationSession("s-slow-old");
      flush(() => setChat({ projectId: "p", sessionId: "s-moved-on" }));
      resolveLookup({ id: "s-slow-old", project_id: "p-old", title: "Late chat" });
      await Promise.resolve();
      await Promise.resolve();
      expect(revealConversation).not.toHaveBeenCalled();
      expect(resumeSession).not.toHaveBeenCalled();

      value.openNotificationSession("s-slow-deleted");
      flush(() => setChat({ projectId: "p", sessionId: "s-moved-again" }));
      rejectDeleted(
        new LycaonApiError("session not found", 404, API_ERROR_CODE.SESSION_NOT_FOUND),
      );
      await Promise.resolve();
      await Promise.resolve();
      expect(connectionMocks.publishNotice).not.toHaveBeenCalled();
      expect(connectionMocks.reportError).not.toHaveBeenCalled();
    } finally {
      dispose();
    }
  });

  it("opens the parent chat first and then the worker drawer when getSession returns a worker chat not in the store", async () => {
    connectionMocks.getSession.mockResolvedValueOnce({
      id: "child-unloaded",
      project_id: "p-old",
      parent_session_id: "s-parent-old",
      title: "Worker child",
    });
    const { value, appStore, setChat, revealConversation, resumeSession, dispose } = drawer(
      { projectId: "p", sessionId: "s1" },
      [],
    );
    resumeSession.mockImplementationOnce(async (row: { projectId: string; sessionId: string }) => {
      appStore.actions.setWorkers([
        {
          label: "implementer",
          id: "job-unloaded",
          child_session_id: "child-unloaded",
          parent_session_id: "s-parent-old",
          project_id: "p-old",
          agent_type: "implementer",
          status: "complete",
          created_at: "2026-01-01T00:00:00Z",
        },
      ]);
      flush(() => setChat({ projectId: row.projectId, sessionId: row.sessionId }));
    });
    try {
      value.openNotificationSession("child-unloaded");
      await vi.waitFor(() => expect(value.drawerContent()).toBe("worker"));
      expect(revealConversation).toHaveBeenCalledTimes(1);
      expect(resumeSession).toHaveBeenCalledWith({
        projectId: "p-old",
        sessionId: "s-parent-old",
        title: "",
      });
      expect(value.selectedWorkerId()).toBe("job-unloaded");

      // If the worker is not found in the parent's loaded workers, the parent chat stays open without opening a drawer.
      connectionMocks.getSession.mockResolvedValueOnce({
        id: "child-missing-worker",
        project_id: "p-old",
        parent_session_id: "s-parent-empty",
        title: "Worker child",
      });
      value.openNotificationSession("child-missing-worker");
      await vi.waitFor(() =>
        expect(resumeSession).toHaveBeenCalledWith({
          projectId: "p-old",
          sessionId: "s-parent-empty",
          title: "",
        }),
      );
      await Promise.resolve();
      await Promise.resolve();
      expect(value.drawerContent()).toBeNull();
    } finally {
      dispose();
    }
  });

  it("does not open the worker drawer if the user moves on after the parent chat opens", async () => {
    connectionMocks.getSession.mockResolvedValueOnce({
      id: "child-moved",
      project_id: "p-old",
      parent_session_id: "s-parent-moved",
      title: "Worker child",
    });
    const { value, appStore, setChat, resumeSession, dispose } = drawer(
      { projectId: "p", sessionId: "s1" },
      [],
    );
    resumeSession.mockImplementationOnce(async (row: { projectId: string; sessionId: string }) => {
      appStore.actions.setWorkers([
        {
          label: "implementer",
          id: "job-moved",
          child_session_id: "child-moved",
          parent_session_id: "s-parent-moved",
          project_id: "p-old",
          agent_type: "implementer",
          status: "complete",
          created_at: "2026-01-01T00:00:00Z",
        },
      ]);
      flush(() => setChat({ projectId: row.projectId, sessionId: row.sessionId }));
      // User immediately moves on to another chat after the parent opens.
      flush(() => setChat({ projectId: "p", sessionId: "s-other-after-parent" }));
    });
    try {
      value.openNotificationSession("child-moved");
      await vi.waitFor(() =>
        expect(resumeSession).toHaveBeenCalledWith({
          projectId: "p-old",
          sessionId: "s-parent-moved",
          title: "",
        }),
      );
      await Promise.resolve();
      await Promise.resolve();
      await Promise.resolve();
      expect(value.drawerContent()).toBeNull();
      expect(value.selectedWorkerId()).toBeNull();
    } finally {
      dispose();
    }
  });

  it("loads workers via listWorkers when store is empty, and aborts if the user moves on during listWorkers", async () => {
    connectionMocks.getSession.mockResolvedValueOnce({
      id: "child-from-server",
      project_id: "p-old",
      parent_session_id: "s-parent-fetch",
      title: "Worker child",
    });
    connectionMocks.listWorkers.mockResolvedValueOnce([
      {
        label: "implementer",
        id: "job-from-server",
        child_session_id: "child-from-server",
        parent_session_id: "s-parent-fetch",
        project_id: "p-old",
        agent_type: "implementer",
        status: "complete",
        created_at: "2026-01-01T00:00:00Z",
      },
    ]);
    const { value, setChat, resumeSession, dispose } = drawer(
      { projectId: "p", sessionId: "s1" },
      [],
    );
    try {
      value.openNotificationSession("child-from-server");
      await vi.waitFor(() => expect(value.drawerContent()).toBe("worker"));
      expect(connectionMocks.listWorkers).toHaveBeenCalledWith("p-old", { sessionId: "s-parent-fetch" });
      expect(value.selectedWorkerId()).toBe("job-from-server");

      // Moving on while listWorkers is in flight must not open the drawer.
      let resolveWorkers!: (workers: Array<Record<string, unknown>>) => void;
      connectionMocks.getSession.mockResolvedValueOnce({
        id: "child-slow-workers",
        project_id: "p-old",
        parent_session_id: "s-parent-slow-workers",
        title: "Worker child",
      });
      connectionMocks.listWorkers.mockImplementationOnce(
        () => new Promise((resolve) => { resolveWorkers = resolve; }),
      );
      value.openNotificationSession("child-slow-workers");
      await vi.waitFor(() =>
        expect(connectionMocks.listWorkers).toHaveBeenCalledWith("p-old", { sessionId: "s-parent-slow-workers" }),
      );
      expect(resumeSession).toHaveBeenCalledWith({
        projectId: "p-old",
        sessionId: "s-parent-slow-workers",
        title: "",
      });
      flush(() => setChat({ projectId: "p", sessionId: "s-left-during-list" }));
      resolveWorkers([
        {
          label: "implementer",
          id: "job-slow-workers",
          child_session_id: "child-slow-workers",
          parent_session_id: "s-parent-slow-workers",
          project_id: "p-old",
          agent_type: "implementer",
          status: "complete",
          created_at: "2026-01-01T00:00:00Z",
        },
      ]);
      await Promise.resolve();
      await Promise.resolve();
      expect(value.drawerContent()).toBeNull();
      expect(value.selectedWorkerId()).toBeNull();
    } finally {
      dispose();
    }
  });

  it("does not open the worker drawer when navigateFromSearch reports the visit was not admitted", async () => {
    const { value, navigateFromSearch, dispose } = drawer(
      { projectId: "p", sessionId: "s1" },
      [],
    );
    navigateFromSearch.mockResolvedValueOnce(false);
    try {
      value.revealInTranscript("p", { sessionId: "s1", workerId: "job-1" });
      await Promise.resolve();
      await Promise.resolve();
      await Promise.resolve();
      expect(value.drawerContent()).toBeNull();
      expect(value.selectedWorkerId()).toBeNull();
    } finally {
      dispose();
    }
  });

  it("ignores a late host lookup when the user navigated away and back to the starting chat", async () => {
    let resolveLookup!: (session: { id: string; project_id: string; title: string }) => void;
    connectionMocks.getSession.mockImplementationOnce(
      () => new Promise((resolve) => { resolveLookup = resolve; }),
    );
    const { value, setChat, revealConversation, resumeSession, dispose } = drawer(
      { projectId: "p", sessionId: "s-a" },
      [],
    );
    try {
      value.openNotificationSession("s-remote");
      // Navigate A -> B -> A while getSession is still in flight.
      flush(() => setChat({ projectId: "p", sessionId: "s-b" }));
      flush(() => setChat({ projectId: "p", sessionId: "s-a" }));

      resolveLookup({ id: "s-remote", project_id: "p-remote", title: "Remote chat" });
      await Promise.resolve();
      await Promise.resolve();
      expect(revealConversation).not.toHaveBeenCalled();
      expect(resumeSession).not.toHaveBeenCalled();
    } finally {
      dispose();
    }
  });
});
