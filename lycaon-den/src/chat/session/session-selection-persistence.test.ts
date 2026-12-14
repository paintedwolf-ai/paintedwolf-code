// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import type { DenAppStateV1 } from "../../../shared/app-state-types.ts";
import { EMPTY_APP_STATE_V1 } from "../../../shared/app-state-types.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { Session } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
import {
  flushAppState,
  getAppStateSnapshot,
  resetAppStateSnapshotForTests,
} from "../../store/app-state-snapshot.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { parseAppState } from "../../platform/persistence/app-state-parse.ts";
import {
  cacheSessionChatFromStore,
  clearSessionChatCacheForTests,
  putSessionChatCache,
  rememberSessionChatFromStore,
  restoreCachedSessionChat,
} from "./session-chat-cache.ts";
import {
  forgetPersistedLastSessionSnapshot,
  parsePersistedSessionSnapshot,
} from "./session-chat-persist.ts";
import { resumeChatSession } from "./session-lifecycle.ts";
import { SESSION_CREATE_PENDING_ID } from "./session-scope.ts";
import { createSessionSwitchGeneration, runResumeSession } from "./session-switch.ts";
import { withBootstrap } from "./session-lifecycle-test-fixture.ts";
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
    workspace_path: `/tmp/${projectId}`,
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

function makeDeps(appStore: ReturnType<typeof createAppStore>, shell: ReturnType<typeof createShellStore>) {
  return {
    returnToHome: () => shell.clearToHome(),
    clearChatForSessionSwitch: (lock?: string) => appStore.actions.clearChatForSessionSwitch(lock),
    beginSessionResumeSwitch: (lock?: string) => appStore.actions.beginSessionResumeSwitch(lock),
    completeChatSessionHydration: () => appStore.actions.completeChatSessionHydration(),
    resetChat: () => appStore.actions.resetChatForSessionSwitch(),
    reportError: vi.fn(),
    openSession: (scope: { projectId: string; sessionId: string }) => shell.commitStageScope(scope),
    setConnected: () => shell.setConnection("connected"),
    snapshotSessionChat: () => cacheSessionChatFromStore(appStore),
    restoreCachedSessionChat: (scope: { projectId: string; sessionId: string }) =>
      restoreCachedSessionChat(appStore, scope),
  };
}

describe("session selection persistence across switches and lifecycle", () => {
  afterEach(() => {
    durableDoc = { ...EMPTY_APP_STATE_V1 };
    resetAppStateSnapshotForTests();
    clearSessionChatCacheForTests();
    vi.clearAllMocks();
  });

  it("same-project A -> B -> A (cached) with delayed reconciliation preserves A on flush before reconciliation completes", async () => {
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

    // Controlled deferred reconciliation for switching B -> A (zero sleeps, explicit entry barrier).
    let enteredBootstrap!: () => void;
    const bootstrapEntered = new Promise<void>((resolve) => {
      enteredBootstrap = resolve;
    });
    let releaseBootstrap!: () => void;
    const bootstrapGate = new Promise<void>((resolve) => {
      releaseBootstrap = resolve;
    });
    let bootstrapCompleted = false;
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
        if (sid === "sess-a") {
          enteredBootstrap();
          await bootstrapGate;
          bootstrapCompleted = true;
        }
        return baseClient.getSessionBootstrap(sid, opts);
      }),
    };

    const switchPromise = runResumeSession({
      generation,
      kind: "same-project",
      scope: { projectId, sessionId: "sess-a" },
      deps: makeDeps(appStore, shell),
      hasClient: true,
      hydrate: async ({ shouldApply, signal }) => {
        await resumeChatSession(appStore, gatedClient, "sess-a", emptyProjects, recents, {
          projectId,
          shouldApply,
          signal,
        });
      },
    });

    await bootstrapEntered;
    expect(bootstrapCompleted).toBe(false);
    expect(shell.state.foreground).toEqual({ projectId, sessionId: "sess-a" });
    await flushAppState();

    try {
      expect(durableDoc.lastActiveProjectId).toBe(projectId);
      expect(durableDoc.lastActiveSessionId).toBe("sess-a");
      expect(recents.state.recents.map((r) => r.sessionId)).toEqual(["sess-b", "sess-a"]);
    } finally {
      releaseBootstrap();
      await switchPromise;
    }
    expect(bootstrapCompleted).toBe(true);
  });

  it("uncached switch B -> C preserves C atomically on flush before bootstrap completes", async () => {
    const projectId = "proj-1";
    const appStore = createAppStore();
    const shell = createShellStore("connected");
    const recents = createRecentsStore();
    const generation = createSessionSwitchGeneration();

    seedCache(projectId, "sess-b", "Session B");
    restoreCachedSessionChat(appStore, { projectId, sessionId: "sess-b" });
    shell.commitStageScope({ projectId, sessionId: "sess-b" });
    rememberSessionChatFromStore(appStore, { projectId, sessionId: "sess-b" });
    await flushAppState();

    let enteredBootstrap!: () => void;
    const bootstrapEntered = new Promise<void>((resolve) => {
      enteredBootstrap = resolve;
    });
    let releaseBootstrap!: () => void;
    const bootstrapGate = new Promise<void>((resolve) => {
      releaseBootstrap = resolve;
    });
    let bootstrapCompleted = false;
    const baseClient = withBootstrap({
      getSession: vi.fn(async (sid: string) => makeSession(projectId, sid, `Session ${sid}`)),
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
        if (sid === "sess-c") {
          enteredBootstrap();
          await bootstrapGate;
          bootstrapCompleted = true;
        }
        return baseClient.getSessionBootstrap(sid, opts);
      }),
    };

    const switchPromise = runResumeSession({
      generation,
      kind: "same-project",
      scope: { projectId, sessionId: "sess-c" },
      deps: makeDeps(appStore, shell),
      hasClient: true,
      hydrate: async ({ shouldApply, signal }) => {
        await resumeChatSession(appStore, gatedClient, "sess-c", emptyProjects, recents, {
          projectId,
          shouldApply,
          signal,
        });
      },
    });

    await bootstrapEntered;
    expect(bootstrapCompleted).toBe(false);
    await flushAppState();
    try {
      expect(durableDoc.lastActiveProjectId).toBe(projectId);
      expect(durableDoc.lastActiveSessionId).toBe("sess-c");
    } finally {
      releaseBootstrap();
      await switchPromise;
    }
    expect(bootstrapCompleted).toBe(true);
  });

  it("pending session creation never overwrites persisted selection until the real session commits", async () => {
    const shell = createShellStore("connected");
    shell.commitStageScope({ projectId: "proj-1", sessionId: "sess-a" });
    await flushAppState();
    expect(durableDoc.lastActiveProjectId).toBe("proj-1");
    expect(durableDoc.lastActiveSessionId).toBe("sess-a");

    shell.commitStageScope({ projectId: "proj-2", sessionId: SESSION_CREATE_PENDING_ID });
    await flushAppState();
    expect(durableDoc.lastActiveProjectId).toBe("proj-1");
    expect(durableDoc.lastActiveSessionId).toBe("sess-a");

    shell.commitStageScope({ projectId: "proj-2", sessionId: "sess-real" });
    await flushAppState();
    expect(durableDoc.lastActiveProjectId).toBe("proj-2");
    expect(durableDoc.lastActiveSessionId).toBe("sess-real");

    // Parser also rejects any persisted pending placeholder and accepts ordinary IDs.
    const parsedPending = parseAppState({
      version: 1,
      recents: [],
      lastActiveProjectId: "proj-2",
      lastActiveSessionId: SESSION_CREATE_PENDING_ID,
    });
    expect(parsedPending.lastActiveProjectId).toBe("proj-2");
    expect(parsedPending.lastActiveSessionId).toBeUndefined();

    const parsedValid = parseAppState({
      version: 1,
      recents: [],
      lastActiveProjectId: "proj-2",
      lastActiveSessionId: "sess-real",
    });
    expect(parsedValid.lastActiveProjectId).toBe("proj-2");
    expect(parsedValid.lastActiveSessionId).toBe("sess-real");

    // Legacy snapshot fallback also rejects SESSION_CREATE_PENDING_ID.
    expect(
      parsePersistedSessionSnapshot({
        scope: { projectId: "proj-2", sessionId: SESSION_CREATE_PENDING_ID },
        touchedAt: 1,
        session: makeSession("proj-2", SESSION_CREATE_PENDING_ID, "Pending"),
        transcript: { tail: [], pages: {}, hasTailGap: false, hasMoreBefore: false, hasMoreAfter: false },
        transcriptWatermark: 0,
        turnClocks: [],
        turnLoads: [],
        workers: [],
        workflowRuns: [],
        workflowCatalog: [],
        blueprints: [],
        pendingCheckpoints: [],
        storeRevisionAtPersist: 1,
      }),
    ).toBeNull();
  });

  it("rapid switch A -> B -> C on the same store prevents a deferred B completion from overwriting C", async () => {
    const projectId = "proj-1";
    const appStore = createAppStore();
    const shell = createShellStore("connected");
    const recents = createRecentsStore();
    const generation = createSessionSwitchGeneration();

    seedCache(projectId, "sess-a", "Session A");
    restoreCachedSessionChat(appStore, { projectId, sessionId: "sess-a" });
    shell.commitStageScope({ projectId, sessionId: "sess-a" });
    rememberSessionChatFromStore(appStore, { projectId, sessionId: "sess-a" });
    await flushAppState();

    let enteredB!: () => void;
    const bEntered = new Promise<void>((resolve) => {
      enteredB = resolve;
    });
    let releaseB!: () => void;
    const bGate = new Promise<void>((resolve) => {
      releaseB = resolve;
    });
    let bCompletedAfterC = false;
    let cCompleted = false;
    const baseClient = withBootstrap({
      getSession: vi.fn(async (sid: string) => makeSession(projectId, sid, `Session ${sid}`)),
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
        if (sid === "sess-b") {
          enteredB();
          await bGate;
          bCompletedAfterC = cCompleted;
        }
        return baseClient.getSessionBootstrap(sid, opts);
      }),
    };
    const deps = makeDeps(appStore, shell);

    // Start switch A -> B and wait until B has actually entered getSessionBootstrap.
    const switchB = runResumeSession({
      generation,
      kind: "same-project",
      scope: { projectId, sessionId: "sess-b" },
      deps,
      hasClient: true,
      hydrate: async ({ shouldApply, signal }) => {
        await resumeChatSession(appStore, gatedClient, "sess-b", emptyProjects, recents, {
          projectId,
          shouldApply,
          signal,
        });
      },
    });
    await bEntered;

    // Now switch to C while B is genuinely paused in getSessionBootstrap; C commits and hydrates.
    await runResumeSession({
      generation,
      kind: "same-project",
      scope: { projectId, sessionId: "sess-c" },
      deps,
      hasClient: true,
      hydrate: async ({ shouldApply, signal }) => {
        await resumeChatSession(appStore, gatedClient, "sess-c", emptyProjects, recents, {
          projectId,
          shouldApply,
          signal,
        });
      },
    });
    cCompleted = true;

    // Now release the deferred B bootstrap; stale completion finishes after C and must not overwrite C.
    releaseB();
    await switchB;
    await flushAppState();

    expect(bCompletedAfterC).toBe(true);

    expect(shell.state.foreground).toEqual({ projectId, sessionId: "sess-c" });
    expect(appStore.state.currentSession?.id).toBe("sess-c");
    expect(durableDoc.lastActiveProjectId).toBe(projectId);
    expect(durableDoc.lastActiveSessionId).toBe("sess-c");
    const persistedSnap = parsePersistedSessionSnapshot(durableDoc.lastSessionSnapshot);
    expect(persistedSnap?.scope.sessionId).toBe("sess-c");
  });

  it("warm switch rejects mismatched cache entries and foreign bootstrap without transient foreign paint", async () => {
    const projectId = "proj-1";
    const appStore = createAppStore();
    const shell = createShellStore("connected");
    const recents = createRecentsStore();
    const generation = createSessionSwitchGeneration();

    // Attempt to admit a mismatched cache entry (foreign project_id under requested scope proj-1:sess-foreign).
    putSessionChatCache({
      scope: { projectId, sessionId: "sess-foreign" },
      touchedAt: 1,
      session: makeSession("proj-other", "sess-foreign", "Foreign"),
      messages: [],
      transcript: { tail: [], pages: {}, hasTailGap: false, hasMoreBefore: false, hasMoreAfter: false },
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

    const restoreSpy = vi.spyOn(appStore.actions, "restoreSessionChatSnapshot");
    const foreignClient = withBootstrap({
      getSession: vi.fn(async () => makeSession("proj-other", "sess-foreign", "Foreign")),
      listSessionMessages: vi.fn(async () => ({ messages: [], watermark: 0, turn_clocks: {}, turn_loads: {} })),
      listWorkers: vi.fn(async () => []),
      listWorkflowRuns: vi.fn(async () => []),
      listWorkflowCatalog: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
      listCheckpoints: vi.fn(async () => []),
    });

    await runResumeSession({
      generation,
      kind: "same-project",
      scope: { projectId, sessionId: "sess-foreign" },
      deps: makeDeps(appStore, shell),
      hasClient: true,
      hydrate: async ({ shouldApply, signal }) => {
        await resumeChatSession(appStore, foreignClient, "sess-foreign", emptyProjects, recents, {
          projectId,
          shouldApply,
          signal,
        });
      },
    });

    // Foreign transcript was never installed even transiently.
    expect(restoreSpy).not.toHaveBeenCalled();
    expect(appStore.state.currentSession).toBeNull();
  });

  it("explicit Home and session retirement clear persisted selection and snapshot atomically", async () => {
    const projectId = "proj-1";
    const appStore = createAppStore();
    const shell = createShellStore("connected");

    seedCache(projectId, "sess-a", "Session A");
    restoreCachedSessionChat(appStore, { projectId, sessionId: "sess-a" });
    shell.commitStageScope({ projectId, sessionId: "sess-a" });
    rememberSessionChatFromStore(appStore, { projectId, sessionId: "sess-a" });
    await flushAppState();
    expect(durableDoc.lastActiveProjectId).toBe(projectId);
    expect(durableDoc.lastActiveSessionId).toBe("sess-a");
    expect(durableDoc.lastSessionSnapshot).toBeDefined();

    // Explicit Home clears all three so no stale snapshot fallback can occur.
    shell.clearToHome();
    await flushAppState();
    expect(durableDoc.lastActiveProjectId).toBeUndefined();
    expect(durableDoc.lastActiveSessionId).toBeUndefined();
    expect(durableDoc.lastSessionSnapshot).toBeUndefined();

    // Re-select and retire: retirement clears both lastActiveSessionId and lastSessionSnapshot.
    shell.commitStageScope({ projectId, sessionId: "sess-a" });
    rememberSessionChatFromStore(appStore, { projectId, sessionId: "sess-a" });
    await flushAppState();
    await forgetPersistedLastSessionSnapshot({ projectId, sessionId: "sess-a" });
    await flushAppState();
    expect(durableDoc.lastActiveProjectId).toBe(projectId);
    expect(durableDoc.lastActiveSessionId).toBeUndefined();
    expect(durableDoc.lastSessionSnapshot).toBeUndefined();
    expect(getAppStateSnapshot().lastActiveSessionId).toBeUndefined();
  });

  it("refuses to display a session owned by a different project", async () => {
    const appStore = createAppStore();
    const recents = createRecentsStore();
    const client = withBootstrap({
      getSession: vi.fn(async () => makeSession("proj-other", "sess-foreign", "Foreign")),
      listSessionMessages: vi.fn(async () => ({ messages: [], watermark: 0, turn_clocks: {}, turn_loads: {} })),
      listWorkers: vi.fn(async () => []),
      listWorkflowRuns: vi.fn(async () => []),
      listWorkflowCatalog: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
      listCheckpoints: vi.fn(async () => []),
    });

    await expect(
      resumeChatSession(appStore, client, "sess-foreign", emptyProjects, recents, {
        projectId: "proj-1",
      }),
    ).rejects.toThrow(/belongs to project proj-other, expected proj-1/);
    expect(appStore.state.currentSession).toBeNull();
  });

  it("evictConversation clears persisted session selection when permanent removal occurs", async () => {
    const shell = createShellStore("connected");
    const appStore = createAppStore();
    seedCache("proj-1", "sess-gone", "Gone");
    restoreCachedSessionChat(appStore, { projectId: "proj-1", sessionId: "sess-gone" });
    shell.commitStageScope({ projectId: "proj-1", sessionId: "sess-gone" });
    rememberSessionChatFromStore(appStore, { projectId: "proj-1", sessionId: "sess-gone" });
    await flushAppState();

    // Simulate permanent session removal handling.
    const err = new LycaonApiError("not found", 404, "session_not_found");
    expect(err.code).toBe("session_not_found");
    shell.evictConversation("proj-1", "sess-gone");
    await flushAppState();

    expect(shell.state.foreground).toBeNull();
    expect(durableDoc.lastActiveSessionId).toBeUndefined();
    expect(durableDoc.lastSessionSnapshot).toBeUndefined();
  });

  it("retiring selected A clears older same-project snapshot B, while retiring B preserves selection A", async () => {
    const projectId = "proj-1";
    const appStore = createAppStore();
    const shell = createShellStore("connected");

    // Persist snapshot B, then select A without overwriting snapshot B yet.
    seedCache(projectId, "sess-b", "Session B");
    restoreCachedSessionChat(appStore, { projectId, sessionId: "sess-b" });
    shell.commitStageScope({ projectId, sessionId: "sess-b" });
    rememberSessionChatFromStore(appStore, { projectId, sessionId: "sess-b" });
    await flushAppState();

    shell.commitStageScope({ projectId, sessionId: "sess-a" });
    await flushAppState();
    expect(durableDoc.lastActiveSessionId).toBe("sess-a");
    expect(parsePersistedSessionSnapshot(durableDoc.lastSessionSnapshot)?.scope.sessionId).toBe("sess-b");

    // Case 1: Retiring B while A is selected drops snapshot B and preserves selection A.
    await forgetPersistedLastSessionSnapshot({ projectId, sessionId: "sess-b" });
    await flushAppState();
    expect(durableDoc.lastActiveProjectId).toBe(projectId);
    expect(durableDoc.lastActiveSessionId).toBe("sess-a");
    expect(durableDoc.lastSessionSnapshot).toBeUndefined();

    // Case 2: Re-seed snapshot B under selection A, then retire A via evictConversation:
    // both lastActiveSessionId AND older snapshot B must clear atomically so cold boot cannot paint B.
    shell.commitStageScope({ projectId, sessionId: "sess-b" });
    rememberSessionChatFromStore(appStore, { projectId, sessionId: "sess-b" });
    await flushAppState();
    shell.commitStageScope({ projectId, sessionId: "sess-a" });
    await flushAppState();
    shell.evictConversation(projectId, "sess-a");
    await flushAppState();

    expect(durableDoc.lastActiveProjectId).toBe(projectId);
    expect(durableDoc.lastActiveSessionId).toBeUndefined();
    expect(durableDoc.lastSessionSnapshot).toBeUndefined();
  });

  it("parsePersistedSessionSnapshot rejects contradictory nested session.id or session.project_id", () => {
    const valid = {
      scope: { projectId: "proj-1", sessionId: "sess-a" },
      touchedAt: 1,
      session: makeSession("proj-1", "sess-a", "A"),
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
      workflowRuns: [],
      workflowCatalog: [],
      blueprints: [],
      pendingCheckpoints: [],
      storeRevisionAtPersist: 1,
    };

    expect(parsePersistedSessionSnapshot(valid)?.scope).toEqual({
      projectId: "proj-1",
      sessionId: "sess-a",
    });
    // Conflicting nested session.id
    expect(
      parsePersistedSessionSnapshot({
        ...valid,
        session: makeSession("proj-1", "sess-b", "B"),
      }),
    ).toBeNull();
    // Conflicting nested session.project_id
    expect(
      parsePersistedSessionSnapshot({
        ...valid,
        session: makeSession("proj-other", "sess-a", "A"),
      }),
    ).toBeNull();
  });

  it("delayed session_not_found cleanup for A cannot erase or reset C when C commits before cleanup finishes", async () => {
    const projectId = "proj-1";
    const appStore = createAppStore();
    const shell = createShellStore("connected");
    const recents = createRecentsStore();
    const generation = createSessionSwitchGeneration();
    const deps = makeDeps(appStore, shell);

    let enteredCleanup!: () => void;
    const cleanupEntered = new Promise<void>((resolve) => {
      enteredCleanup = resolve;
    });
    let releaseCleanup!: () => void;
    const cleanupGate = new Promise<void>((resolve) => {
      releaseCleanup = resolve;
    });
    let cCompleted = false;
    let cleanupCompletedAfterC = false;

    const client = withBootstrap({
      getSession: vi.fn(async (sid: string) => {
        if (sid === "sess-a") {
          throw new LycaonApiError("not found", 404, "session_not_found");
        }
        return makeSession(projectId, sid, `Session ${sid}`);
      }),
      listSessionMessages: vi.fn(async () => ({ messages: [], watermark: 0, turn_clocks: {}, turn_loads: {} })),
      listWorkers: vi.fn(async () => []),
      listWorkflowRuns: vi.fn(async () => []),
      listWorkflowCatalog: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
      listCheckpoints: vi.fn(async () => []),
    });

    // Start resuming missing session A and wait until onSessionNotFound has actually entered.
    const switchA = runResumeSession({
      generation,
      kind: "same-project",
      scope: { projectId, sessionId: "sess-a" },
      deps,
      hasClient: true,
      onSessionNotFound: async (missing) => {
        enteredCleanup();
        await cleanupGate;
        await forgetPersistedLastSessionSnapshot(missing);
        cleanupCompletedAfterC = cCompleted;
      },
      hydrate: async ({ shouldApply, signal }) => {
        await resumeChatSession(appStore, client, "sess-a", emptyProjects, recents, {
          projectId,
          shouldApply,
          signal,
        });
      },
    });
    await cleanupEntered;

    // Before A's cleanup completes, user switches to C and C commits + hydrates.
    await runResumeSession({
      generation,
      kind: "same-project",
      scope: { projectId, sessionId: "sess-c" },
      deps,
      hasClient: true,
      hydrate: async ({ shouldApply, signal }) => {
        await resumeChatSession(appStore, client, "sess-c", emptyProjects, recents, {
          projectId,
          shouldApply,
          signal,
        });
      },
    });
    cCompleted = true;

    // Now let A's delayed cleanup finish after C.
    releaseCleanup();
    await switchA;
    await flushAppState();

    expect(cleanupCompletedAfterC).toBe(true);

    // C remains live in UI and preserved in durable selection + snapshot.
    expect(shell.state.foreground).toEqual({ projectId, sessionId: "sess-c" });
    expect(appStore.state.currentSession?.id).toBe("sess-c");
    expect(durableDoc.lastActiveProjectId).toBe(projectId);
    expect(durableDoc.lastActiveSessionId).toBe("sess-c");
    expect(parsePersistedSessionSnapshot(durableDoc.lastSessionSnapshot)?.scope.sessionId).toBe("sess-c");
  });
});
