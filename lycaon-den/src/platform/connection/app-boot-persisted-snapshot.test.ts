// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { parseAppState } from "../persistence/app-state-parse.ts";
import { clearSessionChatCacheForTests, getSessionChatCache } from "../../chat/session/session-chat-cache.ts";
import { resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { loaded } from "../../store/load-state.ts";
import { startAppBoot } from "./app-boot.ts";
import { appBootPreparation } from "./app-boot-readiness.ts";
import { connectAppBackend, followEngineState } from "./app-connection.ts";
import { dismissBootFallback } from "./boot-fallback.ts";

vi.mock("./app-connection.ts", () => ({
  connectAppBackend: vi.fn().mockResolvedValue({}),
  disconnectAppBackend: vi.fn(),
  captureConnectionGuard: () => () => true,
  captureConnectionAttempt: () => () => true,
  followEngineState: vi.fn().mockResolvedValue(() => {}),
  getLycaonClient: vi.fn().mockReturnValue({}),
  attachKnownBackend: vi.fn(),
  handleSessionGone: vi.fn(),
  subscribeProjectEvents: vi.fn(),
}));

vi.mock("./backend.ts", () => ({
  readSidecarInfo: vi.fn().mockResolvedValue(null),
}));

vi.mock("./boot-fallback.ts", () => ({
  dismissBootFallback: vi.fn().mockResolvedValue(undefined),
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

vi.mock("../../files/tree/files-tree-view-state.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../files/tree/files-tree-view-state.ts")>();
  return {
    ...actual,
    resolveFilesTreeWindowLabel: vi.fn().mockResolvedValue(undefined),
  };
});

vi.mock("../../chat/stream/transcript-viewport-state.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../chat/stream/transcript-viewport-state.ts")>();
  return {
    ...actual,
    resolveTranscriptViewportWindowLabel: vi.fn().mockResolvedValue(undefined),
  };
});

vi.mock("./health.ts", () => ({
  lastSeenStoreRevision: vi.fn().mockReturnValue(7),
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

vi.mock("../persistence/app-state.ts", () => ({
  loadAppState: vi.fn(),
  saveAppState: vi.fn().mockResolvedValue(undefined),
}));

import { loadAppState } from "../persistence/app-state.ts";

function validRawSnapshot(): Record<string, unknown> {
  return {
    scope: { projectId: "p1", sessionId: "s1" },
    touchedAt: 1,
    session: {
      id: "s1",
      root_session_id: "s1",
      project_id: "p1",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      workspace_path: "/tmp/p",
      posture: "build",
      mode: "agent",
      started: true,
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    },
    transcript: {
      tail: [
        {
          id: "m1",
          role: "user",
          origin: "user",
          authority: "user",
          trust_tier: "trusted",
          content: "hi",
          seq: 1,
          created_at: "t",
        },
      ],
      pages: {},
      hasTailGap: false,
      hasMoreBefore: false,
      hasMoreAfter: false,
    },
    transcriptWatermark: 1,
    turnClocks: [],
    turnLoads: [],
    workers: [],
    workflowRuns: [],
    workflowCatalog: [],
    blueprints: [],
    pendingCheckpoints: [],
    storeRevisionAtPersist: 7,
  };
}

function makeBootStores() {
  const seedFromSnapshot = vi.fn();
  return {
    seedFromSnapshot,
    stores: {
      appStore: { actions: { setSidecarStatus: vi.fn() } } as never,
      projects: {
        hydrate: vi.fn().mockResolvedValue(undefined),
        seedFromSnapshot,
        state: { registry: loaded(null), projects: [] },
      } as never,
      recents: { load: vi.fn().mockResolvedValue(undefined), state: { recents: [] } } as never,
      shell: createShellStore("offline"),
      requestedProjectId: "p1",
    },
  };
}

describe("startAppBoot persisted snapshot resilience", () => {
  afterEach(() => {
    clearSessionChatCacheForTests();
    resetAppStateSnapshotForTests();
    vi.clearAllMocks();
  });

  it.each([
    ["omitted", () => { const s = validRawSnapshot(); delete (s.session as Record<string, unknown>).project_id; return s; }],
    ["null", () => { const s = validRawSnapshot(); (s.session as Record<string, unknown>).project_id = null; return s; }],
    ["number", () => { const s = validRawSnapshot(); (s.session as Record<string, unknown>).project_id = 123; return s; }],
    ["blank", () => { const s = validRawSnapshot(); (s.session as Record<string, unknown>).project_id = "   "; return s; }],
  ])("discards only malformed lastSessionSnapshot (%s project_id) and completes normal boot", async (_label, build) => {
    const cachedProjects = [
      {
        id: "p1",
        name: "Proj 1",
        roots: [
          {
            id: "r1",
            path: "/tmp/p",
            is_primary: true,
            label: "p",
            added_at: "t",
            kind: "attached" as const,
          },
        ],
        roots_generation: 1,
        session_count: 1,
        starred: false,
        is_draft: false,
        promotion: null,
        last_activity_at: null,
        last_opened_at: "t",
        created_at: "t",
      },
    ];
    const parsed = parseAppState({
      version: 1,
      recents: [],
      cachedProjects,
      lastActiveProjectId: "p1",
      lastActiveSessionId: "s1",
      lastSessionSnapshot: build(),
    });
    expect(parsed.cachedProjects).toHaveLength(1);
    vi.mocked(loadAppState).mockResolvedValueOnce(parsed);

    const { stores, seedFromSnapshot } = makeBootStores();
    await startAppBoot(stores, new AbortController().signal);
    await vi.waitFor(() => expect(appBootPreparation.ready()).toBe(true));

    expect(seedFromSnapshot).toHaveBeenCalledWith(parsed.cachedProjects);
    expect(getSessionChatCache({ projectId: "p1", sessionId: "s1" })).toBeUndefined();
    expect(dismissBootFallback).toHaveBeenCalledOnce();
    expect(followEngineState).toHaveBeenCalledOnce();
    expect(connectAppBackend).toHaveBeenCalledOnce();
  });

  it("seeds valid persisted lastSessionSnapshot and completes normal boot (control)", async () => {
    const parsed = parseAppState({
      version: 1,
      recents: [],
      lastActiveProjectId: "p1",
      lastActiveSessionId: "s1",
      lastSessionSnapshot: validRawSnapshot(),
    });
    vi.mocked(loadAppState).mockResolvedValueOnce(parsed);

    const { stores } = makeBootStores();
    await startAppBoot(stores, new AbortController().signal);
    await vi.waitFor(() => expect(appBootPreparation.ready()).toBe(true));

    expect(getSessionChatCache({ projectId: "p1", sessionId: "s1" })?.messages.map((m) => m.id)).toEqual(["m1"]);
    expect(dismissBootFallback).toHaveBeenCalledOnce();
    expect(followEngineState).toHaveBeenCalledOnce();
    expect(connectAppBackend).toHaveBeenCalledOnce();
  });
});
