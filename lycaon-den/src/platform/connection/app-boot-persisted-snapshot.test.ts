// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Message, SessionBootstrap } from "../../api/types.ts";
import { parseAppState } from "../persistence/app-state-parse.ts";
import {
  clearSessionChatCacheForTests,
  getSessionChatCache,
  putSessionChatCache,
  restoreCachedSessionChat,
} from "../../chat/session/session-chat-cache.ts";
import { resumeChatSession } from "../../chat/session/session-lifecycle.ts";
import {
  createSessionSwitchGeneration,
  runResumeSession,
} from "../../chat/session/session-switch.ts";
import { clearTranscriptEntryMemory } from "../../chat/transcript/presentation/transcript-entry.ts";
import { resetVisualArtifactSessionMemoryForTests } from "../../chat/visual/visual-artifact-reveal.ts";
import { resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { loaded } from "../../store/load-state.ts";
import hostCorpusJson from "../../api/testdata/host-corpus.json";
import type { HostCorpus } from "../../test/host-corpus.ts";
import { startAppBoot } from "./app-boot.ts";
import { appBootPreparation } from "./app-boot-readiness.ts";
import { connectAppBackend, followEngineState, getLycaonClient } from "./app-connection.ts";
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
  noticeReporterFor: () => ({ reportError: vi.fn() }),
  projectEventsAreSubscribed: vi.fn(() => true),
  resumeProjectEventsAfter: vi.fn(),
  subscribeProjectEvents: vi.fn(),
  waitForProjectEvents: vi.fn().mockResolvedValue(true),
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

const hostCorpus = hostCorpusJson as unknown as HostCorpus;

function hostCorpusBootstrap(): SessionBootstrap {
  const exchange = hostCorpus.exchanges.find((ex) => ex.operation === "getSessionBootstrap");
  if (!exchange?.body) throw new Error("missing getSessionBootstrap exchange in host corpus");
  return structuredClone(exchange.body as SessionBootstrap);
}

function hostCorpusSampleRows() {
  const rows: Message[] = [];
  for (const exchange of hostCorpus.exchanges) {
    const transcript = (exchange.body as { transcript?: { messages?: Message[] } } | undefined)?.transcript;
    rows.push(...(transcript?.messages ?? []));
  }
  for (const envelope of hostCorpus.events) {
    if (envelope.topic === "message") rows.push(envelope.data.message);
  }
  const userRow = rows.find((m) => m.role === "user");
  const assistantRow = rows.find((m) => m.role === "assistant" && m.content.trim().length > 0);
  const toolCallsRow = rows.find((m) => m.role === "assistant" && (m.tool_calls?.length ?? 0) > 0);
  const toolResultRow = rows.find((m) => m.role === "tool" && m.tool_result !== undefined);
  if (!userRow || !assistantRow || !toolCallsRow || !toolResultRow) {
    throw new Error("missing expected api.Message row shapes in host corpus");
  }
  return {
    userRow: structuredClone(userRow),
    assistantRow: structuredClone(assistantRow),
    toolCallsRow: structuredClone(toolCallsRow),
    toolResultRow: structuredClone(toolResultRow),
  };
}

function makeCorpusPersistedSnapshot(
  bootstrap: SessionBootstrap,
  tail: unknown[],
  overrides: Record<string, unknown> = {},
): Record<string, unknown> {
  const session = structuredClone(bootstrap.session);
  return {
    scope: { projectId: session.project_id, sessionId: session.id },
    touchedAt: 1,
    session,
    transcript: {
      tail,
      pages: {},
      hasTailGap: false,
      hasMoreBefore: false,
      hasMoreAfter: false,
    },
    transcriptWatermark: 10,
    turnClocks: [],
    turnLoads: [],
    workers: [],
    workflowRuns: [],
    workflowCatalog: [],
    blueprints: [],
    pendingCheckpoints: [],
    storeRevisionAtPersist: 7,
    ...overrides,
  };
}

function makeRealBootHarness(bootstrap: SessionBootstrap, serverBootstrap: SessionBootstrap) {
  const appStore = createAppStore();
  const shell = createShellStore("offline");
  const project = {
    id: bootstrap.session.project_id,
    name: "Conformance Project",
    roots: [
      {
        id: bootstrap.session.workspace_root_id ?? "root-1",
        path: bootstrap.session.workspace_path,
        is_primary: true,
        label: "conformance",
        added_at: bootstrap.session.created_at,
        kind: "attached" as const,
      },
    ],
    roots_generation: 1,
    session_count: 1,
    starred: false,
    is_draft: false,
    promotion: null,
    last_activity_at: null,
    last_opened_at: bootstrap.session.created_at,
    created_at: bootstrap.session.created_at,
  };
  const getSessionBootstrap = vi.fn().mockResolvedValue(serverBootstrap);
  vi.mocked(getLycaonClient).mockReturnValue({
    getSessionBootstrap,
    getActiveWorkflowRun: vi.fn().mockResolvedValue(null),
    listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [] }),
    listWorkflows: vi.fn().mockResolvedValue([]),
    listBlueprints: vi.fn().mockResolvedValue([]),
    getWorkflowRun: vi.fn().mockResolvedValue(null),
  } as never);
  return {
    appStore,
    shell,
    project,
    getSessionBootstrap,
    stores: {
      appStore,
      projects: {
        byId: (id: string) => (id === project.id ? project : undefined),
        hydrate: vi.fn().mockResolvedValue(undefined),
        seedFromSnapshot: vi.fn(),
        state: { registry: loaded([project]), projects: [project] },
      } as never,
      recents: {
        load: vi.fn().mockResolvedValue(undefined),
        record: vi.fn().mockResolvedValue(undefined),
        state: { recents: [] },
      } as never,
      shell,
    },
  };
}

describe("startAppBoot persisted chat boot-scope resilience", () => {
  afterEach(() => {
    clearSessionChatCacheForTests();
    clearTranscriptEntryMemory();
    resetVisualArtifactSessionMemoryForTests();
    resetAppStateSnapshotForTests();
    vi.clearAllMocks();
  });

  it.each([
    [
      "damaged artifact_ids",
      () => {
        const bootstrap = hostCorpusBootstrap();
        const { assistantRow } = hostCorpusSampleRows();
        const damaged = { ...assistantRow, artifact_ids: [123] };
        return { bootstrap, snapshot: makeCorpusPersistedSnapshot(bootstrap, [damaged]) };
      },
    ],
    [
      "damaged tool_result.visual",
      () => {
        const bootstrap = hostCorpusBootstrap();
        const { toolResultRow } = hostCorpusSampleRows();
        const damaged = {
          ...toolResultRow,
          tool_result: {
            ...toolResultRow.tool_result,
            visual: { id: 123, source: "tool" },
          },
        };
        return { bootstrap, snapshot: makeCorpusPersistedSnapshot(bootstrap, [damaged]) };
      },
    ],
    [
      "null row in persisted messages",
      () => {
        const bootstrap = hostCorpusBootstrap();
        const { assistantRow } = hostCorpusSampleRows();
        return { bootstrap, snapshot: makeCorpusPersistedSnapshot(bootstrap, [null, assistantRow]) };
      },
    ],
    [
      "null entry in turnClocks",
      () => {
        const bootstrap = hostCorpusBootstrap();
        const { assistantRow } = hostCorpusSampleRows();
        return {
          bootstrap,
          snapshot: makeCorpusPersistedSnapshot(bootstrap, [assistantRow], { turnClocks: [null] }),
        };
      },
    ],
    [
      "null entry in turnLoads",
      () => {
        const bootstrap = hostCorpusBootstrap();
        const { assistantRow } = hostCorpusSampleRows();
        return {
          bootstrap,
          snapshot: makeCorpusPersistedSnapshot(bootstrap, [assistantRow], { turnLoads: [null] }),
        };
      },
    ],
    [
      "worker with non-string parent_session_id",
      () => {
        const bootstrap = hostCorpusBootstrap();
        const { assistantRow } = hostCorpusSampleRows();
        return {
          bootstrap,
          snapshot: makeCorpusPersistedSnapshot(bootstrap, [assistantRow], {
            workers: [{ id: "w-1", label: "Worker 1", parent_session_id: 5 }],
          }),
        };
      },
    ],
    [
      "content_parts entry with non-string media_type",
      () => {
        const bootstrap = hostCorpusBootstrap();
        const { userRow } = hostCorpusSampleRows();
        const damaged = {
          ...userRow,
          content_parts: [
            {
              origin: "attachment",
              attachment_kind: "image",
              artifact_id: "art-1",
              media_type: 5,
            },
          ],
        };
        return { bootstrap, snapshot: makeCorpusPersistedSnapshot(bootstrap, [damaged]) };
      },
    ],
    [
      "assistant row with tool_calls [null]",
      () => {
        const bootstrap = hostCorpusBootstrap();
        const { assistantRow } = hostCorpusSampleRows();
        const damaged = { ...assistantRow, tool_calls: [null] };
        return { bootstrap, snapshot: makeCorpusPersistedSnapshot(bootstrap, [damaged]) };
      },
    ],
    [
      "worker with non-string child_session_id",
      () => {
        const bootstrap = hostCorpusBootstrap();
        const { assistantRow } = hostCorpusSampleRows();
        return {
          bootstrap,
          snapshot: makeCorpusPersistedSnapshot(bootstrap, [assistantRow], {
            workers: [
              {
                id: "w-1",
                label: "Worker 1",
                parent_session_id: bootstrap.session.id,
                child_session_id: 5,
              },
            ],
          }),
        };
      },
    ],
  ])("continues boot and loads chat from server on %s", async (_label, buildCase) => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    try {
      const { bootstrap, snapshot } = buildCase();
      const serverBootstrap = structuredClone(bootstrap);
      const { assistantRow } = hostCorpusSampleRows();
      const serverMsg = { ...assistantRow, id: "server-hydrated-msg", content: "loaded from server" };
      serverBootstrap.transcript = {
        ...serverBootstrap.transcript,
        messages: [serverMsg],
      };

      const parsed = parseAppState({
        version: 1,
        recents: [],
        lastActiveProjectId: bootstrap.session.project_id,
        lastActiveSessionId: bootstrap.session.id,
        lastSessionSnapshot: snapshot,
      });
      vi.mocked(loadAppState).mockResolvedValueOnce(parsed);

      const { appStore, shell, stores, getSessionBootstrap } = makeRealBootHarness(bootstrap, serverBootstrap);
      await expect(startAppBoot(stores, new AbortController().signal)).resolves.toBeUndefined();
      await vi.waitFor(() => expect(appBootPreparation.ready()).toBe(true));

      expect(dismissBootFallback).toHaveBeenCalledOnce();
      expect(followEngineState).toHaveBeenCalledOnce();
      expect(connectAppBackend).toHaveBeenCalledOnce();
      expect(getSessionBootstrap).toHaveBeenCalledWith(bootstrap.session.id, expect.anything());
      expect(shell.state.foreground).toEqual({
        projectId: bootstrap.session.project_id,
        sessionId: bootstrap.session.id,
      });
      expect(appStore.state.messages.map((m) => m.id)).toEqual(["server-hydrated-msg"]);
    } finally {
      warn.mockRestore();
    }
  });

  it("shows the saved chat on boot when a message carries an unknown origin", async () => {
    const bootstrap = hostCorpusBootstrap();
    const { assistantRow } = hostCorpusSampleRows();
    const savedRow = {
      ...assistantRow,
      id: "saved-unknown-origin",
      origin: "future_server_origin",
      content: "saved chat with newer origin",
    };
    const snapshot = makeCorpusPersistedSnapshot(bootstrap, [savedRow]);
    const parsed = parseAppState({
      version: 1,
      recents: [],
      lastActiveProjectId: bootstrap.session.project_id,
      lastActiveSessionId: bootstrap.session.id,
      lastSessionSnapshot: snapshot,
    });
    vi.mocked(loadAppState).mockResolvedValueOnce(parsed);

    let resolveServer!: (value: SessionBootstrap) => void;
    const serverPromise = new Promise<SessionBootstrap>((resolve) => {
      resolveServer = resolve;
    });
    const { appStore, shell, stores, getSessionBootstrap } = makeRealBootHarness(bootstrap, bootstrap);
    getSessionBootstrap.mockReturnValueOnce(serverPromise);

    await startAppBoot(stores, new AbortController().signal);
    expect(shell.state.foreground).toEqual({
      projectId: bootstrap.session.project_id,
      sessionId: bootstrap.session.id,
    });
    expect(appStore.state.messages.map((m) => m.id)).toEqual(["saved-unknown-origin"]);

    resolveServer(bootstrap);
    await vi.waitFor(() => expect(appBootPreparation.ready()).toBe(true));
  });

  it("shows the saved chat on boot when a tool call was truncated with an empty name", async () => {
    const bootstrap = hostCorpusBootstrap();
    const { toolCallsRow } = hostCorpusSampleRows();
    const firstCall = toolCallsRow.tool_calls![0]!;
    const savedRow = {
      ...toolCallsRow,
      id: "saved-truncated-tool-call",
      tool_calls: [{ ...firstCall, name: "", args_truncated: true }],
    };
    const snapshot = makeCorpusPersistedSnapshot(bootstrap, [savedRow]);
    const parsed = parseAppState({
      version: 1,
      recents: [],
      lastActiveProjectId: bootstrap.session.project_id,
      lastActiveSessionId: bootstrap.session.id,
      lastSessionSnapshot: snapshot,
    });
    vi.mocked(loadAppState).mockResolvedValueOnce(parsed);

    let resolveServer!: (value: SessionBootstrap) => void;
    const serverPromise = new Promise<SessionBootstrap>((resolve) => {
      resolveServer = resolve;
    });
    const { appStore, shell, stores, getSessionBootstrap } = makeRealBootHarness(bootstrap, bootstrap);
    getSessionBootstrap.mockReturnValueOnce(serverPromise);

    await startAppBoot(stores, new AbortController().signal);
    expect(shell.state.foreground).toEqual({
      projectId: bootstrap.session.project_id,
      sessionId: bootstrap.session.id,
    });
    expect(appStore.state.messages.map((m) => m.id)).toEqual(["saved-truncated-tool-call"]);

    resolveServer(bootstrap);
    await vi.waitFor(() => expect(appBootPreparation.ready()).toBe(true));
  });

  it("loads chat from server in a window opened for one chat when the cached persisted snapshot is damaged", async () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    try {
      const bootstrap = hostCorpusBootstrap();
      const { assistantRow } = hostCorpusSampleRows();
      const damagedSnapshot = makeCorpusPersistedSnapshot(bootstrap, [assistantRow], {
        turnClocks: [null],
      });
      const serverBootstrap = structuredClone(bootstrap);
      const serverMsg = { ...assistantRow, id: "server-window-msg", content: "loaded for window" };
      serverBootstrap.transcript = {
        ...serverBootstrap.transcript,
        messages: [serverMsg],
      };

      const parsed = parseAppState({
        version: 1,
        recents: [],
        lastActiveProjectId: bootstrap.session.project_id,
        lastActiveSessionId: bootstrap.session.id,
        lastSessionSnapshot: damagedSnapshot,
      });
      vi.mocked(loadAppState).mockResolvedValueOnce(parsed);

      const { appStore, shell, stores, getSessionBootstrap } = makeRealBootHarness(bootstrap, serverBootstrap);
      await expect(
        startAppBoot(
          {
            ...stores,
            requestedSession: {
              projectId: bootstrap.session.project_id,
              sessionId: bootstrap.session.id,
            },
          },
          new AbortController().signal,
        ),
      ).resolves.toBeUndefined();
      await vi.waitFor(() => expect(appBootPreparation.ready()).toBe(true));

      expect(warn).toHaveBeenCalledOnce();
      expect(getSessionBootstrap).toHaveBeenCalledWith(bootstrap.session.id, expect.anything());
      expect(shell.state.foreground).toEqual({
        projectId: bootstrap.session.project_id,
        sessionId: bootstrap.session.id,
      });
      expect(appStore.state.messages.map((m) => m.id)).toEqual(["server-window-msg"]);
    } finally {
      warn.mockRestore();
    }
  });

  it("loads chat from server on same-project switch when the cached chat snapshot is damaged", async () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    try {
      const bootstrap = hostCorpusBootstrap();
      const { assistantRow } = hostCorpusSampleRows();
      const targetScope = {
        projectId: bootstrap.session.project_id,
        sessionId: bootstrap.session.id,
      };
      const damagedRow = { ...assistantRow, tool_calls: [null] } as unknown as Message;
      putSessionChatCache({
        scope: targetScope,
        touchedAt: 1,
        session: structuredClone(bootstrap.session),
        transcript: {
          tail: [damagedRow],
          pages: {},
          hasTailGap: false,
          hasMoreBefore: false,
          hasMoreAfter: false,
        },
        messages: [damagedRow],
        transcriptWatermark: 10,
        turnClocks: [],
        turnLoads: [],
        workers: [],
        workerTranscripts: {},
        workflowRuns: [],
        workflowCatalog: [],
        blueprints: [],
        pendingCheckpoints: [],
      });

      const serverBootstrap = structuredClone(bootstrap);
      const serverMsg = { ...assistantRow, id: "server-switch-msg", content: "loaded on switch" };
      serverBootstrap.transcript = {
        ...serverBootstrap.transcript,
        messages: [serverMsg],
      };

      const { appStore, shell, project, stores, getSessionBootstrap } = makeRealBootHarness(bootstrap, serverBootstrap);
      const reportError = vi.fn();
      const client = getLycaonClient()!;
      const switched = await runResumeSession({
        kind: "same-project",
        scope: targetScope,
        hasClient: true,
        generation: createSessionSwitchGeneration(),
        deps: {
          snapshotSessionChat: vi.fn(),
          clearChatForSessionSwitch: (sid) => appStore.actions.clearChatForSessionSwitch(sid),
          restoreCachedSessionChat: (scope) => restoreCachedSessionChat(appStore, scope),
          beginSessionResumeSwitch: (sid) => appStore.actions.beginSessionResumeSwitch(sid),
          openSession: (scope) => {
            shell.beginStageSwitch({ projectId: scope.projectId, kind: "same-project" });
            shell.commitStageScope(scope);
          },
          completeChatSessionHydration: vi.fn(),
          resetChat: () => appStore.actions.resetChatForSessionSwitch(),
          returnToHome: () => shell.clearToHome({ preservePersistedSelection: true }),
          reportError,
        },
        hydrate: ({ shouldApply, signal }) =>
          resumeChatSession(
            appStore,
            client,
            targetScope.sessionId,
            [project as never],
            stores.recents,
            {
              projectId: targetScope.projectId,
              shouldApply,
              signal,
            },
          ),
      });

      expect(warn).toHaveBeenCalledOnce();
      expect(switched).toBe(true);
      expect(reportError).not.toHaveBeenCalled();
      expect(getSessionBootstrap).toHaveBeenCalledWith(bootstrap.session.id, expect.anything());
      expect(shell.state.foreground).toEqual(targetScope);
      expect(appStore.state.messages.map((m) => m.id)).toEqual(["server-switch-msg"]);
    } finally {
      warn.mockRestore();
    }
  });

  it("does not swallow shell stage switch errors inside persisted boot scope", async () => {
    const bootstrap = hostCorpusBootstrap();
    const { assistantRow } = hostCorpusSampleRows();
    const snapshot = makeCorpusPersistedSnapshot(bootstrap, [assistantRow]);
    const parsed = parseAppState({
      version: 1,
      recents: [],
      lastActiveProjectId: bootstrap.session.project_id,
      lastActiveSessionId: bootstrap.session.id,
      lastSessionSnapshot: snapshot,
    });
    vi.mocked(loadAppState).mockResolvedValueOnce(parsed);

    const { shell, stores } = makeRealBootHarness(bootstrap, bootstrap);
    vi.spyOn(shell, "beginStageSwitch").mockImplementationOnce(() => {
      throw new Error("shell stage switch exploded");
    });

    await expect(
      startAppBoot(stores, new AbortController().signal),
    ).rejects.toThrow("shell stage switch exploded");
  });
});
