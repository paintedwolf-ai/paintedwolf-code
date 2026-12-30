// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { loaded, unloaded } from "../../store/load-state.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { startAppBoot, type AppBootStores } from "./app-boot.ts";
import { loadSharedAppState, getAppStateSnapshot } from "../../store/app-state-snapshot.ts";
import { clearSessionChatCacheForTests } from "../../chat/session/session-chat-cache.ts";
import { trimSnapshotForPersist } from "../../chat/session/session-chat-persist.ts";
import type { SessionChatSnapshot } from "../../chat/session/session-chat-snapshot.ts";
import type { DenAppStateV1 } from "../../../shared/app-state-types.ts";

vi.mock("./app-connection.ts", () => ({
  connectAppBackend: vi.fn().mockResolvedValue({}),
  disconnectAppBackend: vi.fn(),
  captureConnectionGuard: () => () => true,
  captureConnectionAttempt: () => () => true,
  followEngineState: vi.fn().mockResolvedValue(() => {}),
  getLycaonClient: vi.fn().mockReturnValue(null),
  attachKnownBackend: vi.fn(),
  waitForKnownBackendHandshake: vi.fn().mockResolvedValue(true),
  handleSessionGone: vi.fn(),
  subscribeProjectEvents: vi.fn(),
}));

vi.mock("./backend.ts", () => ({
  readSidecarInfo: vi.fn().mockResolvedValue(null),
}));

vi.mock("./boot-fallback.ts", () => ({
  dismissBootFallback: vi.fn().mockResolvedValue(undefined),
}));

vi.mock("../../store/app-state-snapshot.ts", () => ({
  loadSharedAppState: vi.fn().mockResolvedValue({ version: 1, recents: [] }),
  getAppStateSnapshot: vi.fn().mockReturnValue({ version: 1, recents: [] }),
  persistAppState: vi.fn().mockResolvedValue(undefined),
}));

vi.mock("../persistence/app-state-sync.ts", () => ({
  applyBootAppStateSnapshot: vi.fn(),
  subscribeAppStateBroadcast: vi.fn(() => () => {}),
}));

vi.mock("../../files/documents/files-hot-exit-window.ts", () => ({
  watchWindowExitForHotExit: vi.fn(),
}));

vi.mock("../../files/tree/files-tree-view-window.ts", () => ({
  watchWindowExitForFilesTreeView: vi.fn(),
}));

vi.mock("../persistence/app-state-window.ts", () => ({
  watchWindowExitForAppState: vi.fn(),
}));

vi.mock("../../files/tree/files-tree-view-state.ts", () => ({
  resolveFilesTreeWindowLabel: vi.fn().mockResolvedValue(undefined),
}));

vi.mock("../../chat/stream/transcript-viewport-state.ts", () => ({
  resolveTranscriptViewportWindowLabel: vi.fn().mockResolvedValue(undefined),
}));

vi.mock("./health.ts", () => ({
  lastSeenStoreRevision: vi.fn().mockReturnValue(1),
}));

vi.mock("../../settings/system/debug-prefs.ts", () => ({
  fullDebugLoggingPref: vi.fn(() => false),
}));

vi.mock("../../chat/stream/den-main-thread-perf.ts", () => ({
  installMainThreadPerfObserver: vi.fn(),
}));

vi.mock("../../settings/system/onboarding-prefs.ts", () => ({
  firstRunSetupCompletedPref: vi.fn(() => true),
  onboardingPrefsReady: vi.fn(() => true),
}));

function makePersistedWithProjectId(projectId: unknown) {
  const base: SessionChatSnapshot = {
    scope: { projectId: "p1", sessionId: "s1" },
    touchedAt: 1,
    session: {
      mode: "agent",
      started: true,
      root_session_id: "s1",
      id: "s1",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "p1",
      workspace_path: "/tmp/p1",
      posture: "build",
      status: "idle",
      created_at: "2026-01-01T00:00:00Z",
      activity_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    },
    transcript: {
      tail: [],
      pages: {},
      hasTailGap: false,
      hasMoreBefore: false,
      hasMoreAfter: false,
    },
    messages: [],
    transcriptWatermark: 1,
    turnClocks: [],
    turnLoads: [],
    workers: [],
    workerTranscripts: {},
    workflowRuns: [],
    workflowCatalog: [],
    blueprints: [],
    pendingCheckpoints: [],
  };
  const persisted = trimSnapshotForPersist(base);
  return {
    ...persisted,
    session: {
      ...persisted.session,
      project_id: projectId,
    },
  };
}

describe("startAppBoot persisted session validation", () => {
  afterEach(() => {
    clearSessionChatCacheForTests();
    vi.clearAllMocks();
  });

  it.each([undefined, null, "", "   "])(
    "rejects a saved session with valid id and missing/blank project_id (%s) and starts normally",
    async (badProjectId) => {
      const appState: DenAppStateV1 = {
        version: 1,
        recents: [],
        lastActiveProjectId: "p1",
        lastActiveSessionId: "s1",
        lastSessionSnapshot: makePersistedWithProjectId(badProjectId),
      };
      vi.mocked(loadSharedAppState).mockResolvedValue(appState);
      vi.mocked(getAppStateSnapshot).mockReturnValue(appState);

      const restoreSessionChatSnapshot = vi.fn();
      const shell = createShellStore("offline");
      const project = { id: "p1", name: "Project One", roots: [] };
      const stores = {
        appStore: {
          state: {
            sidecarStatus: "disconnected",
            currentSession: null,
            transcript: { tail: [], pages: {}, hasTailGap: false, hasMoreBefore: false, hasMoreAfter: false },
          },
          actions: {
            restoreSessionChatSnapshot,
            resetChatForSessionSwitch: vi.fn(),
            setSidecarStatus: vi.fn(),
            setBackendDisconnected: vi.fn(),
            setSessionError: vi.fn(),
          },
        },
        projects: {
          state: { projects: [project], registry: loaded(null), load: loaded([project]) },
          byId: (id: string) => (id === "p1" ? project : undefined),
          hydrate: vi.fn().mockResolvedValue(undefined),
          seedFromCache: vi.fn(),
          refresh: vi.fn().mockResolvedValue(undefined),
        },
        recents: {
          state: { recents: [], entries: [], load: unloaded() },
          load: vi.fn().mockResolvedValue(undefined),
          loadFromAppState: vi.fn(),
          hydrateFromAppState: vi.fn(),
          refresh: vi.fn().mockResolvedValue(undefined),
        },
        projectSessions: {
          refresh: vi.fn().mockResolvedValue(undefined),
        },
        shell,
      } as unknown as AppBootStores;

      const controller = new AbortController();
      // Abort right after loadSharedAppState + applyPersistedBootScope if connectAppBackend is reached.
      await expect(startAppBoot(stores, controller.signal)).resolves.toBeUndefined();
      expect(restoreSessionChatSnapshot).not.toHaveBeenCalled();
    },
  );
});
