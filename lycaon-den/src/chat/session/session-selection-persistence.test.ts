// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import type { DenAppStateV1 } from "../../../shared/app-state-types.ts";
import { EMPTY_APP_STATE_V1 } from "../../../shared/app-state-types.ts";
import { createAppStore } from "../../store/app-state.ts";
import {
  flushAppState,
  getAppStateSnapshot,
  resetAppStateSnapshotForTests,
} from "../../store/app-state-snapshot.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { createShellStore } from "../../store/shell-store.ts";
import {
  clearSessionChatCacheForTests,
  putSessionChatCache,
  rememberSessionChatFromStore,
  restoreCachedSessionChat,
} from "./session-chat-cache.ts";
import { parsePersistedSessionSnapshot } from "./session-chat-persist.ts";
import { resumeChatSession } from "./session-lifecycle.ts";
import { createSessionSwitchGeneration, runResumeSession } from "./session-switch.ts";
import { withBootstrap } from "./session-lifecycle-test-fixture.ts";
import type { Session } from "../../api/types.ts";
import { emptyProjects } from "../../test/projects-fixture.ts";

let durableDoc: DenAppStateV1 = { ...EMPTY_APP_STATE_V1 };

vi.mock("../../platform/persistence/app-state.ts", () => ({
  loadAppState: vi.fn(async () => structuredClone(durableDoc)),
  patchAppState: vi.fn(async (patch: Record<string, unknown>) => {
    const next: Record<string, unknown> = { ...durableDoc };
    for (const [k, v] of Object.entries(patch)) {
      if (v === null) delete next[k];
      else next[k] = structuredClone(v);
    }
    durableDoc = next as DenAppStateV1;
    return structuredClone(durableDoc);
  }),
}));

vi.mock("../../platform/connection/app-connection.ts", () => ({
  noticeReporterFor: () => ({ reportError: vi.fn() }),
  onSessionEvent: vi.fn(() => () => undefined),
  resumeProjectEventsAfter: vi.fn(),
}));

function makeSession(projectId: string, sessionId: string, title: string): Session {
  return {
    mode: "agent",
    started: true,
    root_session_id: sessionId,
    id: sessionId,
    owner_person_id: "00000000-0000-4000-8000-000000000002",
    project_id: projectId,
    workspace_path: "/tmp/proj-1",
    posture: "build",
    status: "idle",
    title,
    created_at: "2026-12-14T00:00:00Z",
    activity_at: "2026-12-14T00:00:00Z",
    updated_at: "2026-12-14T00:00:00Z",
  };
}

function seedCache(projectId: string, sessionId: string, title: string) {
  const session = makeSession(projectId, sessionId, title);
  putSessionChatCache({
    scope: { projectId, sessionId },
    touchedAt: 1,
    session,
    messages: [],
    transcript: {
      tail: [],
      pages: {},
      hasTailGap: false,
      hasMoreBefore: false,
      hasMoreAfter: false,
    },
    transcriptWatermark: 0,
    turnClocks: [],
    turnLoads: [],
    workers: [],
    workerTranscripts: {},
    workflowRuns: [],
    workflowCatalog: [],
    blueprints: [],
    pendingCheckpoints: [],
  });
}

describe("session selection persistence across switches and cold boot", () => {
  afterEach(() => {
    durableDoc = { ...EMPTY_APP_STATE_V1 };
    resetAppStateSnapshotForTests();
    clearSessionChatCacheForTests();
    vi.clearAllMocks();
  });

  it("same-project A -> B -> A with delayed reconciliation preserves A on flush before reconciliation completes", async () => {
    const projectId = "proj-1";
    const appStore = createAppStore();
    const shell = createShellStore("connected");
    const recents = createRecentsStore();
    const generation = createSessionSwitchGeneration();

    // Deliberate recents order: A prompted first, then B created (B is head of recents).
    await recents.recordSessionActivity({ projectId, sessionId: "sess-a", title: "Session A" });
    await recents.recordSessionActivity({ projectId, sessionId: "sess-b", title: "Session B" });
    expect(recents.state.recents.map((r) => r.sessionId)).toEqual(["sess-b", "sess-a"]);

    seedCache(projectId, "sess-a", "Session A");
    seedCache(projectId, "sess-b", "Session B");

    // Start settled on B.
    restoreCachedSessionChat(appStore, { projectId, sessionId: "sess-b" });
    shell.commitStageScope({ projectId, sessionId: "sess-b" });
    rememberSessionChatFromStore(appStore, { projectId, sessionId: "sess-b" });
    await flushAppState();

    // Controlled deferred reconciliation for switching B -> A (no sleeps).
    let releaseBootstrap!: () => void;
    const bootstrapGate = new Promise<void>((resolve) => {
      releaseBootstrap = resolve;
    });
    const baseClient = withBootstrap({
      getSession: vi.fn(async (sid: string) => makeSession(projectId, sid, sid === "sess-a" ? "Session A" : "Session B")),
      listSessionMessages: vi.fn(async () => ({ messages: [], watermark: 0, turn_clocks: {}, turn_loads: {} })),
      listWorkers: vi.fn(async () => []),
      listWorkflowRuns: vi.fn(async () => []),
      listWorkflowCatalog: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
      listCheckpoints: vi.fn(async () => []),
    });
    const gatedClient = {
      ...baseClient,
      getSessionBootstrap: vi.fn(async (sid: string, opts?: { signal?: AbortSignal }) => {
        if (sid === "sess-a") await bootstrapGate;
        return baseClient.getSessionBootstrap(sid, opts);
      }),
    };

    const deps = {
      returnToHome: () => shell.clearToHome(),
      clearChatForSessionSwitch: (lock?: string) => appStore.actions.clearChatForSessionSwitch(lock),
      beginSessionResumeSwitch: (lock?: string) => appStore.actions.beginSessionResumeSwitch(lock),
      completeChatSessionHydration: () => appStore.actions.completeChatSessionHydration(),
      resetChat: () => appStore.actions.resetChatForSessionSwitch(),
      reportError: vi.fn(),
      openSession: (scope: { projectId: string; sessionId: string }) => shell.commitStageScope(scope),
      setConnected: () => shell.setConnection("connected"),
      snapshotSessionChat: () => rememberSessionChatFromStore(appStore),
      restoreCachedSessionChat: (scope: { projectId: string; sessionId: string }) =>
        restoreCachedSessionChat(appStore, scope),
    };

    // Initiate switch B -> A; foreground commits synchronously while reconciliation stays pending.
    const switchPromise = runResumeSession({
      generation,
      kind: "same-project",
      scope: { projectId, sessionId: "sess-a" },
      deps,
      hasClient: true,
      hydrate: async ({ shouldApply, signal }) => {
        await resumeChatSession(appStore, gatedClient, "sess-a", emptyProjects, recents, {
          projectId,
          shouldApply,
          signal,
        });
      },
    });

    expect(shell.state.foreground).toEqual({ projectId, sessionId: "sess-a" });

    // Flush durable app state BEFORE reconciliation finishes (simulates window close / restart).
    await flushAppState();

    // Inspect durable persisted selection before reconciliation finishes.
    const persistedSnap = parsePersistedSessionSnapshot(durableDoc.lastSessionSnapshot);
    const durableSelectedSession =
      (durableDoc as DenAppStateV1 & { lastActiveSessionId?: string }).lastActiveSessionId ??
      persistedSnap?.scope.sessionId;
    const inMemorySnap = parsePersistedSessionSnapshot(getAppStateSnapshot().lastSessionSnapshot);

    try {
      expect(durableDoc.lastActiveProjectId).toBe(projectId);
      expect(durableSelectedSession).toBe("sess-a");
      // Outgoing B must not overwrite persisted snapshot with B while A is foreground.
      if (persistedSnap) {
        expect(persistedSnap.scope.sessionId).toBe("sess-a");
      }
      if (inMemorySnap) {
        expect(inMemorySnap.scope.sessionId).toBe("sess-a");
      }
      // Deliberate recents ordering remains untouched.
      expect(recents.state.recents.map((r) => r.sessionId)).toEqual(["sess-b", "sess-a"]);
    } finally {
      releaseBootstrap();
      await switchPromise;
    }
  });
});
