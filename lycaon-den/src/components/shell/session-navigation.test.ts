// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { beforeEach, describe, expect, it, onTestFinished, vi } from "vitest";
import { createSessionNavigation } from "./session-navigation.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createShellStore } from "../../store/shell-store.ts";
import type { SessionSummary } from "../../api/types.ts";
import { LycaonApiError } from "../../api/http.ts";
const seams = vi.hoisted(() => ({ update: vi.fn(), hydrate: vi.fn(), create: vi.fn(), report: vi.fn(), retire: vi.fn(),
  remove: vi.fn(), processes: vi.fn(), confirm: vi.fn() }));
vi.mock("../../platform/connection/app-connection.ts", () => ({ getLycaonClient: () => ({ updateSession: seams.update,
  deleteSession: seams.remove, listProjectBackgroundProcesses: seams.processes }),
  getEntityRetire: () => ({ session: seams.retire }), noticeReporterFor: () => ({ reportError: seams.report }),
  projectEventsAreSubscribed: () => true, subscribeProjectEvents: vi.fn(), waitForProjectEvents: vi.fn(async () => true) }));
vi.mock("../../platform/interaction/confirm-dialog.ts", async (original) => ({
  ...(await original<typeof import("../../platform/interaction/confirm-dialog.ts")>()), confirmDestructive: seams.confirm }));
vi.mock("../../chat/session/session-lifecycle.ts", async (original) => ({
  ...(await original<typeof import("../../chat/session/session-lifecycle.ts")>()),
  resumeChatSession: seams.hydrate,
  createSessionForProject: seams.create,
}));

function mountNavigation(navView: "projects" | "settings" = "projects") {
  const shell = createShellStore("connected"); const appStore = createAppStore();
  shell.commitStageScope({ projectId: "project", sessionId: "session" });
  appStore.actions.setCurrentSession({ id: "session", project_id: "project", status: "idle", title: "Original" } as never);
  appStore.actions.installTranscriptBaseline("session", [], 0);
  const recents = { state: { recents: [] }, registerSession: vi.fn(async () => undefined) };
  const [rows, setRows] = createSignal<SessionSummary[]>([]);
  const projectSessions = {
    state: { projectId: "project", get rows() { return rows(); }, sort: "recent" },
    setProject: vi.fn(), setSort: vi.fn(), insertRow: vi.fn(), refresh: vi.fn(async () => undefined),
  };
  const calls = { showProjects: vi.fn(), closeSearch: vi.fn(), closeCrossbar: vi.fn(), closeLauncher: vi.fn(),
    revealConversation: vi.fn(async () => true), focusComposer: vi.fn() };
  const navigation = createRoot((dispose) => {
    onTestFinished(dispose);
    return createSessionNavigation({ shell, appStore, recents: recents as never, projectSessions: projectSessions as never,
      projects: { state: { projects: [] }, byId: () => ({ roots: [] }) } as never,
      activeChat: () => shell.state.foreground ? { projectId: shell.state.foreground.projectId, sessionId: shell.state.foreground.sessionId } : null,
      nav: () => navView, conversationInLayout: () => false, ...calls });
  });
  flush();
  return { shell, appStore, recents, projectSessions, setRows, calls, navigation };
}

beforeEach(() => vi.clearAllMocks());
describe("shell session navigation", () => {
  it("publishes renamed host titles and scopes mutation failures", async () => {
    const { navigation, appStore, recents, projectSessions } = mountNavigation();
    seams.update.mockResolvedValueOnce({ title: "  Host title  " });
    await navigation.renameSession({ projectId: "project", sessionId: "session" }, "Requested");
    expect(appStore.state.currentSession?.title).toBe("Host title");
    expect(recents.registerSession).toHaveBeenCalledWith({ projectId: "project", sessionId: "session", title: "Host title" });
    expect(projectSessions.refresh).toHaveBeenCalledOnce();
    const error = new Error("Rename failed"); seams.update.mockRejectedValueOnce(error);
    await navigation.renameSession({ projectId: "project", sessionId: "session" }, "Failed");
    expect(seams.report).toHaveBeenCalledWith(error);
    expect(appStore.state.currentSession?.title).toBe("Host title");
  });

  it("runs same-project and cross-project hydration through the session switch service", async () => {
    const { navigation, shell, appStore, projectSessions } = mountNavigation();
    expect(projectSessions.setProject).toHaveBeenCalledWith("project");
    seams.hydrate.mockImplementation(async (store: ReturnType<typeof createAppStore>, _client, sessionId: string, _projects, _recents, options: { projectId: string }) => {
      store.actions.setCurrentSession({ id: sessionId, project_id: options.projectId, status: "idle" } as never);
      store.actions.installTranscriptBaseline(sessionId, [], 0);
    });
    await navigation.resumeSession({ projectId: "project", sessionId: "second", title: "Second" });
    expect(shell.state.foreground?.sessionId).toBe("second"); expect(appStore.state.chatHydrationLock).toBeUndefined();
    await navigation.resumeSession({ projectId: "other", sessionId: "third", title: "Third" });
    expect(shell.state.activeProjectId).toBe("other"); expect(appStore.state.currentSession?.id).toBe("third");
    flush();
    expect(projectSessions.setProject).toHaveBeenLastCalledWith("other");
    expect(appStore.state.chatHydrationLock).toBeUndefined();
    seams.hydrate.mockRejectedValueOnce(new LycaonApiError("gone", 404, "session_not_found"));
    await navigation.resumeSession({ projectId: "other", sessionId: "gone", title: "Gone" });
    expect(seams.retire).toHaveBeenCalledWith({ projectId: "other", sessionId: "gone" });
    expect(shell.state.activeProjectId).toBeNull(); expect(appStore.state.currentSession).toBeUndefined();
    flush();
    expect(projectSessions.setProject).toHaveBeenLastCalledWith(null);
    expect(seams.report).toHaveBeenCalled();
  });

  it("preserves opening tokens and focuses an already fresh chat", async () => {
    const { navigation, shell, calls } = mountNavigation();
    await navigation.startNewChat("project");
    expect(calls.focusComposer).toHaveBeenCalledOnce();
    const token = navigation.beginWorkspaceOpening("Garden");
    navigation.abandonWorkspaceOpening(token + 1); expect(shell.state.opening?.token).toBe(token);
    navigation.abandonWorkspaceOpening(token); expect(shell.state.opening).toBeNull();
    expect(calls.showProjects).toHaveBeenCalled();
  });

  it("reuses an empty session when New chat leaves Settings", async () => {
    const { navigation, shell, calls } = mountNavigation("settings");
    await navigation.startNewChat("project");
    expect(calls.showProjects).toHaveBeenCalledOnce();
    expect(calls.focusComposer).toHaveBeenCalledOnce();
    expect(seams.create).not.toHaveBeenCalled();
    expect(shell.state.foreground?.sessionId).toBe("session");
  });

  it("does not reuse a loading, mismatched, or populated session on New chat", async () => {
    seams.create.mockImplementation(async (_client, projectId: string) => ({
      id: `fresh-${seams.create.mock.calls.length}`,
      project_id: projectId,
      status: "idle",
    }));

    // Loading / switching: messages are cleared while chatHydrationLock is held.
    const loading = mountNavigation();
    loading.appStore.actions.clearChatForSessionSwitch("session");
    await loading.navigation.startNewChat("project");
    expect(seams.create).toHaveBeenCalledTimes(1);
    expect(loading.shell.state.foreground?.sessionId).toBe("fresh-1");

    // Mismatched transcriptSessionId: empty messages belong to another session.
    const mismatched = mountNavigation();
    mismatched.appStore.actions.installTranscriptBaseline("other-session", [], 0);
    await mismatched.navigation.startNewChat("project");
    expect(seams.create).toHaveBeenCalledTimes(2);
    expect(mismatched.shell.state.foreground?.sessionId).toBe("fresh-2");

    // Populated session: existing user message prevents reuse.
    const populated = mountNavigation();
    populated.appStore.actions.installTranscriptBaseline("session", [
      { id: "m1", role: "user", content: "hello", seq: 1, ord: 1 } as never,
    ], 1);
    await populated.navigation.startNewChat("project");
    expect(seams.create).toHaveBeenCalledTimes(3);
    expect(populated.shell.state.foreground?.sessionId).toBe("fresh-3");
  });

  it("archiving the last chat in a project clears currentSession and removes it from the sidebar", async () => {
    const { navigation, shell, appStore, projectSessions, setRows } = mountNavigation();
    seams.update.mockResolvedValueOnce({ id: "session", archived: true });
    flush(() => setRows([
      { mode: "agent" as const, started: true, id: "session", project_id: "project", title: "Original", pin_rank: null, message_count: 0, activity_at: "t", created_at: "t", posture: "build", status: "idle", owner_person_id: "u1" } as never,
    ]));
    (projectSessions as Record<string, unknown>).removeRow = vi.fn((id: string) => {
      setRows((rows) => rows.filter((r) => r.id !== id));
    });
    expect(navigation.sidebarSections().chats).toHaveLength(1);

    await navigation.archiveSidebarSession({
      projectId: "project",
      sessionId: "session",
      title: "Original",
      activityAtMs: 0,
      pinRank: null,
      messageCount: 0,
    });

    expect(shell.state.foreground).toBeNull();
    expect(appStore.state.currentSession).toBeUndefined();
    flush();
    expect(navigation.sidebarSections().chats).toHaveLength(0);
  });

  it("asks again before deleting a chat whose commands changed, then opens the next recent chat", async () => {
    const { navigation, shell, recents, projectSessions } = mountNavigation();
    const removeRow = vi.fn();
    Object.assign(projectSessions, { removeRow });
    Object.assign(recents.state, { recents: [
      { projectId: "project", sessionId: "session", title: "Original" },
      { projectId: "project", sessionId: "next", title: "Next" },
    ] });
    seams.hydrate.mockImplementation(async (store: ReturnType<typeof createAppStore>, _client, sessionId: string, _projects, _recents, options: { projectId: string }) => {
      store.actions.setCurrentSession({ id: sessionId, project_id: options.projectId, status: "idle" } as never);
      store.actions.installTranscriptBaseline(sessionId, [], 0);
    });
    const running = { handle: "proc-1", process_id: "proc-1", session_id: "session", command: "npm run dev", running: true };
    seams.processes.mockResolvedValue({ processes: [] });
    seams.confirm.mockResolvedValueOnce(true).mockResolvedValueOnce(false).mockResolvedValue(true);
    seams.remove.mockImplementationOnce(async () => {
      seams.processes.mockResolvedValue({ processes: [running] });
      throw new LycaonApiError("changed", 409, "session_background_changed");
    });
    const row = { projectId: "project", sessionId: "session", title: "Original", activityAtMs: 0, pinRank: null, messageCount: 0 };

    await navigation.deleteSidebarSession(row);
    expect(seams.confirm).toHaveBeenCalledTimes(2);
    expect(seams.confirm.mock.calls[1]?.[0]).toMatchObject({ message: expect.stringContaining("npm run dev") });
    expect(seams.remove).toHaveBeenCalledOnce();
    expect(removeRow).not.toHaveBeenCalled();
    expect(shell.state.foreground?.sessionId).toBe("session");

    await navigation.deleteSidebarSession(row);
    expect(seams.remove).toHaveBeenLastCalledWith("session", { backgroundAdmission: "reviewed", expectedBackgroundProcesses: ["proc-1"] });
    expect(removeRow).toHaveBeenCalledExactlyOnceWith("session");
    expect(shell.state.foreground?.sessionId).toBe("next");
    expect(seams.report).not.toHaveBeenCalled();
  });
});
