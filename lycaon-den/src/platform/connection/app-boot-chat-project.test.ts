// @vitest-environment jsdom
import { beforeEach, expect, it, vi } from "vitest";
import type { BoardView, Project, Session, SessionBootstrap } from "../../api/types.ts";
import type { CachedProject } from "../../../shared/app-state-types.ts";
import type { LycaonClient } from "../../api/client.ts";
import { createAppStore } from "../../store/app-state.ts";
import { captureSessionChatFromStore, clearSessionChatCacheForTests } from "../../chat/session/session-chat-cache.ts";
import { trimSnapshotForPersist } from "../../chat/session/session-chat-persist.ts";
import { connectionServicesFixture } from "../../test/connection-services-fixture.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { startAppBoot, type AppBootStores } from "./app-boot.ts";

const app = vi.hoisted(() => ({
  client: null as unknown,
  saved: {} as Record<string, unknown>,
  subscribed: [] as string[],
  reported: [] as unknown[],
}));

vi.mock("./app-connection.ts", async (original) => ({
  ...await original<typeof import("./app-connection.ts")>(),
  connectAppBackend: async () => ({}),
  attachKnownBackend: () => undefined,
  disconnectAppBackend: () => undefined,
  captureConnectionGuard: () => () => true,
  followEngineState: async () => () => undefined,
  getLycaonClient: () => app.client,
  noticeReporterFor: () => ({ reportError: (error: unknown) => app.reported.push(error), publish: () => undefined }),
  subscribeProjectEvents: (_store: unknown, projectId: string) => { app.subscribed.push(projectId); },
  waitForProjectEvents: async () => true,
  resumeProjectEventsAfter: () => undefined,
}));
vi.mock("../../store/app-state-snapshot.ts", async (original) => ({
  ...await original<typeof import("../../store/app-state-snapshot.ts")>(),
  loadSharedAppState: async () => app.saved,
  getAppStateSnapshot: () => app.saved,
  persistAppState: async (patch: Record<string, unknown>) => { Object.assign(app.saved, patch); },
}));
vi.mock("./boot-fallback.ts", () => ({ dismissBootFallback: async () => undefined }));
vi.mock("../../files/documents/files-hot-exit-window.ts", () => ({ watchWindowExitForHotExit: () => undefined }));
vi.mock("../../files/tree/files-tree-view-window.ts", () => ({ watchWindowExitForFilesTreeView: () => undefined }));
vi.mock("../persistence/app-state-window.ts", () => ({ watchWindowExitForAppState: () => undefined }));

const session = (id: string, projectId: string): Session => ({
  id, root_session_id: id, project_id: projectId, owner_person_id: "person",
  posture: "build", mode: "agent", started: true, status: "idle",
  created_at: "t", activity_at: "t", updated_at: "t",
});

const cachedProject = (id: string): CachedProject => ({
  id, name: id, roots: [], outside_root_id: `${id}-outside`, roots_generation: 0, session_count: 1,
  starred: false, is_draft: false, promotion: null, last_activity_at: null,
  last_opened_at: "2026-01-01T00:00:00Z", created_at: "2026-01-01T00:00:00Z",
});

const bootstrap = (shown: Session): SessionBootstrap => ({
  event_cursor: "0", session: shown,
  transcript: { messages: [], watermark: 0, turn_clocks: {}, turn_loads: {} },
  progress: { steps: [], revision: 0 },
  turn_clock: { session_id: shown.id, active_ms: 0, work_ms: 0, running: false },
  findings: { findings: [], revision: 0 },
  queue: { queue_items: [], hold: false, sending: false, revision: 0 },
  coordinator: {}, background_outputs: [], previews: [], workers: [], checkpoints: [],
});

/** The board names a repository, so the start goes on to read that repository's status. */
const board = (sessionId: string) => ({
  session_id: sessionId, git: { available: true, repo_id: "repo", label: "repo", others: [], others_truncated: 0, dirty: true, staged_count: 0, unstaged_count: 1 },
}) as unknown as BoardView;

/** A host with a chat in each of two projects that records which project each read names. */
function twoProjectHost() {
  const chats: Record<string, Session> = {
    "chat-a": session("chat-a", "project-a"), "chat-b": session("chat-b", "project-b"),
  };
  const boards: string[] = [];
  const git: string[] = [];
  const client: LycaonClient = stubClient({
    listProjects: async (): Promise<Project[]> => { throw new Error("offline"); },
    getSessionBootstrap: async (id: string) => bootstrap(chats[id]!),
    createSession: async ({ project_id: projectId }: { project_id: string }) =>
      chats["chat-new"] = session("chat-new", projectId),
    getBoard: async (projectId: string, sessionId: string) => {
      boards.push(`${projectId}/${sessionId}`);
      return board(sessionId);
    },
    listGitRepos: async (projectId: string) => { git.push(projectId); return { repos: [] }; },
    getGitStatus: async (projectId: string) => { git.push(projectId); throw new Error("no repository"); },
    getActiveWorkflowRun: async () => undefined,
    listSessionWorkflowRuns: async () => ({ runs: [] }),
    listWorkflows: async () => [],
    listBlueprints: async () => [],
  });
  return { client, boards, git };
}

function paintedChat(): unknown {
  const store = createAppStore();
  store.actions.setCurrentSession(session("chat-a", "project-a"));
  store.actions.installTranscriptBaseline("chat-a", [], 0);
  const snapshot = captureSessionChatFromStore(store, { projectId: "project-a", sessionId: "chat-a" })!;
  return JSON.parse(JSON.stringify(trimSnapshotForPersist(snapshot)));
}

type Start = { name: string; chat: string; saved?: () => object; window?: Partial<AppBootStores> };
const STARTS: Start[] = [
  { name: "the chat painted from disk", chat: "chat-a", saved: () => ({ lastActiveSessionId: "chat-a", lastSessionSnapshot: paintedChat() }) },
  { name: "the last chat, without a painted copy", chat: "chat-a", saved: () => ({ lastActiveSessionId: "chat-a" }) },
  { name: "a new chat in the last project", chat: "chat-new" },
  { name: "the chat a window was opened for", chat: "chat-a", window: { requestedSession: { projectId: "project-a", sessionId: "chat-a" } } },
];

beforeEach(() => {
  clearSessionChatCacheForTests();
  app.subscribed.length = 0;
  app.reported.length = 0;
});

it.each(STARTS)("starts with $name in that chat's project", async ({ chat, saved, window }) => {
  const host = twoProjectHost();
  app.client = host.client;
  app.saved = {
    version: 1, recents: [], lastActiveProjectId: "project-a",
    cachedProjects: [cachedProject("project-b"), cachedProject("project-a")], ...saved?.(),
  };
  const services = connectionServicesFixture();
  const controller = new AbortController();
  await startAppBoot({
    appStore: services.app, projects: services.projects, recents: services.recents, shell: services.shell, ...window,
  }, controller.signal);

  await vi.waitFor(() => {
    expect(host.boards).toContain(`project-a/${chat}`);
    expect(host.git).toContain("project-a");
  });
  expect(services.shell.state.foreground).toEqual({ projectId: "project-a", sessionId: chat });
  expect(services.app.state.currentSession).toMatchObject({ id: chat, project_id: "project-a" });
  expect(services.app.state.chatHydrationLock).toBeUndefined();
  expect(services.app.state.board?.session_id).toBe(chat);
  expect(host.boards).toEqual([`project-a/${chat}`]);
  expect(new Set(host.git)).toEqual(new Set(["project-a"]));
  expect(new Set(app.subscribed)).toEqual(new Set(["project-a"]));
  expect(app.reported).toEqual([]);
  controller.abort();
});
