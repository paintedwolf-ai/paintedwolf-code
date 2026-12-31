// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { loaded, unloaded } from "../../store/load-state.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { LycaonApiError } from "../../api/http.ts";
import {
  attachKnownBackend,
  connectAppBackend,
  disconnectAppBackend,
  followEngineState,
  handleSessionGone,
  waitForKnownBackendHandshake,
} from "./app-connection.ts";
import { noteHostInfo, resetHostIdentityForTest } from "./host-identity.ts";
import { testHostInfo } from "./host-identity-test.ts";
import { readSidecarInfo } from "./backend.ts";
import { dismissBootFallback } from "./boot-fallback.ts";
import { firstRunSetupCompletedPref, onboardingPrefsReady } from "../../settings/system/onboarding-prefs.ts";
import { startAppBoot } from "./app-boot.ts";
import { appBootPreparation } from "./app-boot-readiness.ts";
import { applyBootAppStateSnapshot, subscribeAppStateBroadcast } from "../persistence/app-state-sync.ts";
import { loadSharedAppState, getAppStateSnapshot, persistAppState } from "../../store/app-state-snapshot.ts";
import {
  parsePersistedSessionSnapshot,
  clearPersistedLastSessionSnapshot,
  forgetPersistedLastSessionSnapshot,
  persistedSnapshotMatchesRevision,
} from "../../chat/session/session-chat-persist.ts";
import * as sessionReconcile from "../../chat/session/session-reconcile.ts";
import * as sessionSwitch from "../../chat/session/session-switch.ts";
import * as sessionCache from "../../chat/session/session-chat-cache.ts";
import { cachedToProject } from "../../store/boot-cache-model.ts";
import type { CachedProject } from "../../../shared/app-state-types.ts";
import { watchWindowExitForHotExit } from "../../files/documents/files-hot-exit-window.ts";
import { watchWindowExitForFilesTreeView } from "../../files/tree/files-tree-view-window.ts";
import { watchWindowExitForAppState } from "../persistence/app-state-window.ts";

vi.mock("./app-connection.ts", () => ({
  connectAppBackend: vi.fn().mockResolvedValue({}),
  disconnectAppBackend: vi.fn(),
  captureConnectionAttempt: () => () => true,
  captureConnectionGuard: () => () => true,
  followEngineState: vi.fn().mockResolvedValue(() => {}),
  getLycaonClient: vi.fn().mockReturnValue({}),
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

vi.mock("../../chat/session/session-chat-persist.ts", () => ({
  parsePersistedSessionSnapshot: vi.fn().mockReturnValue(null),
  persistedSnapshotMatchesRevision: vi.fn().mockReturnValue(true),
  seedSessionChatCacheFromPersisted: vi.fn().mockReturnValue(null),
  clearPersistedLastSessionSnapshot: vi.fn().mockResolvedValue(undefined),
  clearPersistedLastSessionSnapshotForScope: vi.fn().mockResolvedValue(undefined),
  forgetPersistedLastSessionSnapshot: vi.fn().mockResolvedValue(undefined),
  persistedSessionRetirePatch: vi.fn().mockReturnValue(null),
  toSessionChatSnapshot: vi.fn((snap: unknown) => snap),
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

describe("startAppBoot", () => {
  it("registers preservation before the initial durable-state read settles", async () => {
    let finish!: () => void;
    vi.mocked(loadSharedAppState).mockImplementationOnce(() => new Promise((resolve) => {
      finish = () => resolve({ version: 1, recents: [] } as never);
    }));
    const boot = startAppBoot({
      appStore: { actions: { setSidecarStatus: vi.fn() } } as never,
      projects: { hydrate: vi.fn().mockResolvedValue(undefined), state: { registry: loaded(null), projects: [] } } as never,
      recents: { load: vi.fn().mockResolvedValue(undefined), state: { recents: [] } } as never,
      shell: createShellStore("offline"),
    }, new AbortController().signal);
    expect(watchWindowExitForHotExit).toHaveBeenCalledOnce();
    expect(watchWindowExitForFilesTreeView).toHaveBeenCalledOnce();
    expect(watchWindowExitForAppState).toHaveBeenCalledOnce();
    finish();
    await boot;
  });
  it.each(["connected", "offline"])("holds sends through splash dismissal and backend reconciliation: %s", async (outcome) => {
    let dismiss!: () => void;
    let connect!: () => void;
    vi.mocked(dismissBootFallback).mockImplementationOnce(() => new Promise<void>((resolve) => { dismiss = resolve; }));
    vi.mocked(connectAppBackend).mockImplementationOnce(async () => {
      await new Promise<void>((resolve) => { connect = resolve; });
      if (outcome === "offline") throw new Error("offline");
      return {} as never;
    });
    const boot = startAppBoot({
      appStore: { actions: { setSidecarStatus: vi.fn() } } as never,
      projects: { hydrate: vi.fn().mockResolvedValue(undefined), state: { registry: loaded(null), projects: [] } } as never,
      recents: { load: vi.fn().mockResolvedValue(undefined), state: { recents: [] } } as never,
      shell: createShellStore("offline"),
    }, new AbortController().signal);
    expect(appBootPreparation.ready()).toBe(false);
    await vi.waitFor(() => expect(dismiss).toBeTypeOf("function"));
    expect(appBootPreparation.ready()).toBe(false);
    dismiss();
    await boot;
    expect(appBootPreparation.ready()).toBe(false);
    connect();
    await vi.waitFor(() => expect(appBootPreparation.ready()).toBe(true));
  });
  afterEach(() => {
    vi.restoreAllMocks();
    vi.clearAllMocks();
    vi.mocked(persistedSnapshotMatchesRevision).mockReturnValue(true);
    vi.mocked(persistAppState).mockResolvedValue(undefined);
    vi.mocked(getAppStateSnapshot).mockReturnValue({ version: 1, recents: [] } as never);
    vi.mocked(firstRunSetupCompletedPref).mockReturnValue(true);
    vi.mocked(onboardingPrefsReady).mockReturnValue(true);
  });

  it.each([true, false])("revalidates the saved project after a host revision change (exists=%s)", async (exists) => {
    const scope = { projectId: "restart-project", sessionId: "saved-chat" };
    const bootState = {
      version: 1 as const, recents: [], lastActiveProjectId: scope.projectId,
      lastSessionSnapshot: { scope },
    };
    vi.mocked(getAppStateSnapshot).mockReturnValue(bootState as never);
    vi.mocked(persistAppState).mockImplementation(async (patch) => { Object.assign(bootState, patch); });
    vi.mocked(parsePersistedSessionSnapshot).mockReturnValueOnce({ scope } as never);
    vi.mocked(persistedSnapshotMatchesRevision).mockReturnValue(false);
    const dropCache = vi.spyOn(sessionCache, "dropSessionChatCache");
    const resume = vi.spyOn(sessionSwitch, "runResumeSession").mockImplementation(async ({ scope: resumed, deps }) => {
      expect(clearPersistedLastSessionSnapshot).toHaveBeenCalled();
      deps.openSession(resumed);
      return true;
    });
    let connected = false;
    vi.mocked(connectAppBackend).mockImplementationOnce(async () => {
      connected = true;
      return {} as never;
    });
    const shell = createShellStore("offline");
    const resetChatForSessionSwitch = vi.fn();
    await startAppBoot({
      appStore: { actions: {
        setSidecarStatus: vi.fn(), restoreSessionChatSnapshot: vi.fn(), resetChatForSessionSwitch,
      } } as never,
      projects: {
        seedFromSnapshot: vi.fn(),
        byId: (id: string) => id === scope.projectId && (!connected || exists) ? { id } : undefined,
        state: { registry: loaded(null), projects: [] },
      } as never,
      recents: {
        load: vi.fn().mockResolvedValue(undefined),
        state: { recents: [{ projectId: "another-project", sessionId: "another-chat" }, scope] },
      } as never,
      shell,
    }, new AbortController().signal);
    await vi.waitFor(() => expect(resetChatForSessionSwitch).toHaveBeenCalled());
    if (exists) {
      await vi.waitFor(() => expect(resume).toHaveBeenCalled());
      expect(shell.state.foreground).toEqual(scope);
      expect(bootState.lastActiveProjectId).toBe(scope.projectId);
      expect(dropCache).toHaveBeenCalledWith(scope);
    } else {
      await vi.waitFor(() => expect(shell.state.activeProjectId).toBeNull());
      expect(resume).not.toHaveBeenCalled();
      expect(bootState.lastActiveProjectId).toBeUndefined();
    }
  });

  it("hydrates stores and dismisses the splash after bootstrap", async () => {
    const recents = {
      load: vi.fn().mockResolvedValue(undefined),
      state: { recents: [] },
    };
    const projects = {
      seedFromSnapshot: vi.fn(),
      hydrate: vi.fn().mockResolvedValue(undefined),
      state: { registry: loaded(null), projects: [] },
    };
    const shell = createShellStore("offline");
    const appStore = { actions: { setSidecarStatus: vi.fn() } } as never;

    await startAppBoot({
      appStore,
      projects: projects as never,
      recents: recents as never,
      shell,
    }, new AbortController().signal);

    expect(recents.load).toHaveBeenCalledOnce();
    expect(dismissBootFallback).toHaveBeenCalledOnce();
    await vi.waitFor(() => expect(disconnectAppBackend).toHaveBeenCalledOnce());
    await vi.waitFor(() => expect(projects.hydrate).not.toHaveBeenCalled());
    // The window follows the shell's engine before it connects to one.
    expect(followEngineState).toHaveBeenCalledWith(appStore);
    expect(vi.mocked(followEngineState).mock.invocationCallOrder[0])
      .toBeLessThan(vi.mocked(disconnectAppBackend).mock.invocationCallOrder[0]!);
  });

  it("dismisses the splash before backend connect finishes", async () => {
    let releaseConnect!: () => void;
    const connectGate = new Promise<void>((resolve) => {
      releaseConnect = () => resolve();
    });
    vi.mocked(connectAppBackend).mockImplementation(async () => {
      await connectGate;
      return {} as never;
    });

    const recents = {
      load: vi.fn().mockResolvedValue(undefined),
      state: { recents: [] },
    };
    const projects = {
      hydrate: vi.fn().mockResolvedValue(undefined),
      state: { registry: loaded(null), projects: [] },
    };
    const shell = createShellStore("offline");
    const appStore = { actions: { setSidecarStatus: vi.fn() } } as never;

    await startAppBoot({
      appStore,
      projects: projects as never,
      recents: recents as never,
      shell,
    }, new AbortController().signal);

    expect(dismissBootFallback).toHaveBeenCalledOnce();
    expect(connectAppBackend).toHaveBeenCalledOnce();
    expect(projects.hydrate).not.toHaveBeenCalled();

    releaseConnect();
    await vi.waitFor(() => expect(connectAppBackend).toHaveBeenCalledOnce());
    expect(projects.hydrate).not.toHaveBeenCalled();
  });

  it("holds the brand splash for unlatched first-run until Shell reveals the gate", async () => {
    vi.mocked(firstRunSetupCompletedPref).mockReturnValue(false);
    vi.mocked(onboardingPrefsReady).mockReturnValue(true);

    const recents = {
      load: vi.fn().mockResolvedValue(undefined),
      state: { recents: [] },
    };
    const projects = {
      hydrate: vi.fn().mockResolvedValue(undefined),
      state: { registry: loaded(null), projects: [] },
    };
    const shell = createShellStore("offline");
    const appStore = { actions: { setSidecarStatus: vi.fn() } } as never;

    await startAppBoot({
      appStore,
      projects: projects as never,
      recents: recents as never,
      shell,
    }, new AbortController().signal);

    expect(applyBootAppStateSnapshot).toHaveBeenCalledOnce();
    expect(dismissBootFallback).not.toHaveBeenCalled();
  });

  it("reveals the app even when local bootstrap throws", async () => {
    const recents = {
      load: vi.fn().mockRejectedValue(new Error("recents failed")),
    };
    const projects = { hydrate: vi.fn().mockResolvedValue(undefined) };
    const shell = createShellStore("offline");
    const appStore = { actions: { setSidecarStatus: vi.fn() } } as never;

    await expect(
      startAppBoot({
        appStore,
        projects: projects as never,
        recents: recents as never,
        shell,
      }, new AbortController().signal),
    ).rejects.toThrow("recents failed");

    // Dismissing the splash reveals the root after boot failure.
    expect(dismissBootFallback).toHaveBeenCalledOnce();
    expect(projects.hydrate).not.toHaveBeenCalled();
  });

  it("hydrates projects and clears home when boot scope references a missing project", async () => {
    vi.mocked(connectAppBackend).mockRejectedValueOnce(new Error("sidecar down"));

    const cached: CachedProject = {
      id: "gone-project",
      name: "Ghost",
      roots: [],
      outside_root_id: "0e5f1c2a-6b7d-4e8f-9a0b-1c2d3e4f5a6b",
      roots_generation: 0,
      session_count: 0,
      starred: false,
      is_draft: false,
      promotion: null,
      last_activity_at: null,
      last_opened_at: "2026-01-01T00:00:00Z",
      created_at: "2026-01-01T00:00:00Z",
    };
    const bootState = {
      version: 1 as const,
      recents: [],
      lastActiveProjectId: "gone-project",
      cachedProjects: [cached],
      lastSessionSnapshot: { scope: { projectId: "gone-project", sessionId: "sess-1" } },
    };
    vi.mocked(loadSharedAppState).mockResolvedValueOnce(bootState as never);
    vi.mocked(getAppStateSnapshot).mockReturnValue(bootState as never);
    vi.mocked(parsePersistedSessionSnapshot).mockReturnValueOnce({
      scope: { projectId: "gone-project", sessionId: "sess-1" },
      session: {
        id: "sess-1",
        project_id: "gone-project",
        workspace_path: "/tmp/ghost",
      },
      messages: [],
      touchedAt: Date.now(),
      transcriptWatermark: 0,
      workers: [],
      workerTranscripts: {},
      workflowRuns: [],
      workflowCatalog: [],
      blueprints: [],
      pendingCheckpoints: [],
      storeRevisionAtPersist: 1,
    } as never);

    const shell = createShellStore("offline");
    const resetChatForSessionSwitch = vi.fn();
    const restoreSessionChatSnapshot = vi.fn();
    const recents = { load: vi.fn().mockResolvedValue(undefined) };

    const projectsState = {
      registry: unloaded<null>(),
      projects: [cachedToProject(cached)],
    };
    const projects = {
      seedFromSnapshot: vi.fn((rows: readonly CachedProject[]) => {
        projectsState.projects = rows.map(cachedToProject);
      }),
      hydrate: vi.fn(async () => {
        projectsState.projects = [];
        projectsState.registry = loaded(null);
      }),
      byId: vi.fn((id: string) =>
        projectsState.projects.find((project) => project.id === id),
      ),
      state: projectsState,
    };

    await startAppBoot({
      appStore: {
        actions: {
          resetChatForSessionSwitch,
          restoreSessionChatSnapshot,
          setSidecarStatus: vi.fn(),
        },
      } as never,
      projects: projects as never,
      recents: recents as never,
      shell,
    }, new AbortController().signal);

    await vi.waitFor(() => expect(projects.hydrate).toHaveBeenCalledOnce());
    await vi.waitFor(() => expect(resetChatForSessionSwitch).toHaveBeenCalledOnce());
    expect(shell.state.activeProjectId).toBeNull();
    expect(persistAppState).toHaveBeenCalledWith({
      lastActiveProjectId: undefined,
      lastActiveSessionId: undefined,
      lastSessionSnapshot: undefined,
      cachedProjects: undefined,
    });
  });

  it("still marks projects loaded when backend connect fails at boot", async () => {
    vi.mocked(connectAppBackend).mockRejectedValueOnce(new Error("sidecar down"));

    const recents = { load: vi.fn().mockResolvedValue(undefined) };
    const hydrate = vi.fn().mockResolvedValue(undefined);
    const projects = {
      seedFromSnapshot: vi.fn(),
      hydrate,
      byId: vi.fn(),
      state: { registry: unloaded(), projects: [] },
    };
    const shell = createShellStore("offline");
    const appStore = { actions: { setSidecarStatus: vi.fn() } } as never;

    await startAppBoot({
      appStore,
      projects: projects as never,
      recents: recents as never,
      shell,
    }, new AbortController().signal);

    await vi.waitFor(() => expect(hydrate).toHaveBeenCalledOnce());
  });

  it("hydrates the project registry for an attached item window", async () => {
    vi.mocked(readSidecarInfo).mockResolvedValueOnce({
      baseUrl: "http://127.0.0.1:1234",
      apiToken: "test-token",
    });
    const recents = {
      load: vi.fn().mockResolvedValue(undefined),
      state: { recents: [] },
    };
    const projects = {
      seedFromSnapshot: vi.fn(),
      hydrate: vi.fn().mockResolvedValue(undefined),
      byId: vi.fn(),
      state: { registry: loaded(null), projects: [] },
    };

    await startAppBoot({
      appStore: { actions: { setSidecarStatus: vi.fn() } } as never,
      projects: projects as never,
      recents: recents as never,
      shell: createShellStore("offline"),
      attachOnly: true,
    }, new AbortController().signal);

    await vi.waitFor(() => expect(attachKnownBackend).toHaveBeenCalledOnce());
    expect(connectAppBackend).not.toHaveBeenCalled();
    expect(projects.hydrate).toHaveBeenCalledOnce();
  });

  it("opens an attached Context window at its requested project without a session", async () => {
    vi.mocked(readSidecarInfo).mockResolvedValueOnce({
      baseUrl: "http://127.0.0.1:1234",
      apiToken: "test-token",
    });
    const shell = createShellStore("offline");
    const projects = {
      seedFromSnapshot: vi.fn(),
      hydrate: vi.fn().mockResolvedValue(undefined),
      byId: vi.fn((id: string) => (id === "project-1" ? {} : undefined)),
      state: { registry: loaded(null), projects: [] },
    };

    await startAppBoot({
      appStore: { actions: { setSidecarStatus: vi.fn() } } as never,
      projects: projects as never,
      recents: {
        load: vi.fn().mockResolvedValue(undefined),
        state: { recents: [] },
      } as never,
      shell,
      requestedProjectId: "project-1",
      attachOnly: true,
    }, new AbortController().signal);

    await vi.waitFor(() =>
      expect(shell.state.activeProjectId).toBe("project-1"),
    );
    expect(shell.state.foreground).toBeNull();
  });

  it("projects the persisted snapshot at boot and subscribes for broadcasts", async () => {
    const recents = {
      load: vi.fn().mockResolvedValue(undefined),
      state: { recents: [] },
    };
    const projects = {
      seedFromSnapshot: vi.fn(),
      hydrate: vi.fn().mockResolvedValue(undefined),
      byId: vi.fn(),
      state: { registry: loaded(null), projects: [] },
    };
    const shell = createShellStore("offline");
    const appStore = { actions: { setSidecarStatus: vi.fn() } } as never;

    await startAppBoot({
      appStore,
      projects: projects as never,
      recents: recents as never,
      shell,
    }, new AbortController().signal);

    expect(applyBootAppStateSnapshot).toHaveBeenCalledOnce();
    expect(subscribeAppStateBroadcast).toHaveBeenCalledOnce();
  });

  it("never paints a mismatched snapshot and restores lastActiveSessionId over recents[0]", async () => {
    const bootState = {
      version: 1 as const,
      recents: [
        { projectId: "proj-1", sessionId: "sess-b", title: "B" },
        { projectId: "proj-1", sessionId: "sess-a", title: "A" },
      ],
      lastActiveProjectId: "proj-1",
      lastActiveSessionId: "sess-a",
      lastSessionSnapshot: { scope: { projectId: "proj-1", sessionId: "sess-b" } },
    };
    vi.mocked(loadSharedAppState).mockResolvedValueOnce(bootState as never);
    vi.mocked(getAppStateSnapshot).mockReturnValue(bootState as never);
    vi.mocked(parsePersistedSessionSnapshot).mockReturnValue({
      scope: { projectId: "proj-1", sessionId: "sess-b" },
      session: { id: "sess-b", project_id: "proj-1", workspace_path: "/tmp/proj-1" },
    } as never);
    const resume = vi.spyOn(sessionSwitch, "runResumeSession").mockImplementation(async ({ scope, deps }) => {
      deps.openSession(scope);
      return true;
    });
    const restoreSessionChatSnapshot = vi.fn();
    const shell = createShellStore("offline");

    await startAppBoot({
      appStore: {
        actions: {
          setSidecarStatus: vi.fn(),
          restoreSessionChatSnapshot,
          resetChatForSessionSwitch: vi.fn(),
        },
      } as never,
      projects: {
        seedFromSnapshot: vi.fn(),
        byId: (id: string) => (id === "proj-1" ? { id } : undefined),
        state: { registry: loaded(null), projects: [] },
      } as never,
      recents: {
        load: vi.fn().mockResolvedValue(undefined),
        state: { recents: bootState.recents },
      } as never,
      shell,
    }, new AbortController().signal);

    await vi.waitFor(() => expect(resume).toHaveBeenCalledOnce());
    expect(restoreSessionChatSnapshot).not.toHaveBeenCalled();
    expect(resume.mock.calls[0]?.[0].scope).toEqual({ projectId: "proj-1", sessionId: "sess-a" });
    expect(shell.state.foreground).toEqual({ projectId: "proj-1", sessionId: "sess-a" });
  });

  it("preserves lastActiveSessionId across a host revision change instead of falling back to recents[0]", async () => {
    const bootState = {
      version: 1 as const,
      recents: [
        { projectId: "proj-1", sessionId: "sess-b", title: "B" },
        { projectId: "proj-1", sessionId: "sess-a", title: "A" },
      ],
      lastActiveProjectId: "proj-1",
      lastActiveSessionId: "sess-a",
      lastSessionSnapshot: { scope: { projectId: "proj-1", sessionId: "sess-a" } },
    };
    vi.mocked(getAppStateSnapshot).mockReturnValue(bootState as never);
    vi.mocked(parsePersistedSessionSnapshot).mockReturnValueOnce({
      scope: { projectId: "proj-1", sessionId: "sess-a" },
      session: { id: "sess-a", project_id: "proj-1", workspace_path: "/tmp/proj-1" },
    } as never);
    vi.mocked(persistedSnapshotMatchesRevision).mockReturnValue(false);
    const resume = vi.spyOn(sessionSwitch, "runResumeSession").mockImplementation(async ({ scope, deps }) => {
      deps.openSession(scope);
      return true;
    });
    const shell = createShellStore("offline");

    await startAppBoot({
      appStore: {
        actions: {
          setSidecarStatus: vi.fn(),
          restoreSessionChatSnapshot: vi.fn(),
          resetChatForSessionSwitch: vi.fn(),
        },
      } as never,
      projects: {
        seedFromSnapshot: vi.fn(),
        byId: (id: string) => (id === "proj-1" ? { id } : undefined),
        state: { registry: loaded(null), projects: [] },
      } as never,
      recents: {
        load: vi.fn().mockResolvedValue(undefined),
        state: { recents: bootState.recents },
      } as never,
      shell,
    }, new AbortController().signal);

    await vi.waitFor(() => expect(resume).toHaveBeenCalledOnce());
    expect(resume.mock.calls[0]?.[0].scope).toEqual({ projectId: "proj-1", sessionId: "sess-a" });
    expect(clearPersistedLastSessionSnapshot).toHaveBeenCalled();
  });

  it("transient offline boot clears the live stage without wiping persisted selection", async () => {
    vi.mocked(connectAppBackend).mockRejectedValueOnce(new Error("transient offline"));
    const bootState = {
      version: 1 as const,
      recents: [],
      lastActiveProjectId: "proj-1",
      lastActiveSessionId: "sess-a",
      lastSessionSnapshot: { scope: { projectId: "proj-1", sessionId: "sess-a" } },
    };
    vi.mocked(loadSharedAppState).mockResolvedValueOnce(bootState as never);
    vi.mocked(getAppStateSnapshot).mockReturnValue(bootState as never);
    vi.mocked(parsePersistedSessionSnapshot).mockReturnValueOnce({
      scope: { projectId: "proj-1", sessionId: "sess-a" },
      session: { id: "sess-a", project_id: "proj-1", workspace_path: "/tmp/proj-1" },
    } as never);
    const shell = createShellStore("offline");
    const resetChatForSessionSwitch = vi.fn();

    await startAppBoot({
      appStore: {
        actions: {
          setSidecarStatus: vi.fn(),
          restoreSessionChatSnapshot: vi.fn(),
          resetChatForSessionSwitch,
        },
      } as never,
      projects: {
        seedFromSnapshot: vi.fn(),
        hydrate: vi.fn().mockResolvedValue(undefined),
        byId: (id: string) => (id === "proj-1" ? { id } : undefined),
        state: { registry: unloaded(), projects: [{ id: "proj-1" }] },
      } as never,
      recents: {
        load: vi.fn().mockResolvedValue(undefined),
        state: { recents: [] },
      } as never,
      shell,
    }, new AbortController().signal);

    await vi.waitFor(() => expect(resetChatForSessionSwitch).toHaveBeenCalledOnce());
    expect(shell.state.activeProjectId).toBeNull();
    expect(persistAppState).not.toHaveBeenCalledWith(
      expect.objectContaining({ lastActiveProjectId: undefined }),
    );
    expect(clearPersistedLastSessionSnapshot).not.toHaveBeenCalled();
  });

  it("restores the persisted snapshot when no session id is saved", async () => {
    const bootState = {
      version: 1 as const,
      recents: [],
      lastActiveProjectId: "proj-1",
      lastSessionSnapshot: { scope: { projectId: "proj-1", sessionId: "sess-saved" } },
    };
    vi.mocked(loadSharedAppState).mockResolvedValueOnce(bootState as never);
    vi.mocked(getAppStateSnapshot).mockReturnValue(bootState as never);
    vi.mocked(parsePersistedSessionSnapshot).mockReturnValueOnce({
      scope: { projectId: "proj-1", sessionId: "sess-saved" },
      session: { id: "sess-saved", project_id: "proj-1", workspace_path: "/tmp/proj-1" },
    } as never);
    const restoreSessionChatSnapshot = vi.fn();
    const shell = createShellStore("offline");

    await startAppBoot({
      appStore: {
        actions: {
          setSidecarStatus: vi.fn(),
          restoreSessionChatSnapshot,
          resetChatForSessionSwitch: vi.fn(),
        },
      } as never,
      projects: {
        seedFromSnapshot: vi.fn(),
        byId: (id: string) => (id === "proj-1" ? { id } : undefined),
        state: { registry: loaded(null), projects: [] },
      } as never,
      recents: {
        load: vi.fn().mockResolvedValue(undefined),
        state: { recents: [] },
      } as never,
      shell,
    }, new AbortController().signal);

    expect(restoreSessionChatSnapshot).toHaveBeenCalledOnce();
    expect(shell.state.foreground).toEqual({ projectId: "proj-1", sessionId: "sess-saved" });
  });

  it("cold boot after retiring A (with stale snapshot B cleared) does not paint B, while retiring B still restores A", async () => {
    // Outcome 1: After retiring A cleared both lastActiveSessionId and stale snapshot B,
    // cold boot does not paint B and falls back to recents cleanly.
    const afterRetireA = {
      version: 1 as const,
      recents: [{ projectId: "proj-1", sessionId: "sess-c", title: "C" }],
      lastActiveProjectId: "proj-1",
      lastActiveSessionId: undefined,
      lastSessionSnapshot: undefined,
    };
    vi.mocked(loadSharedAppState).mockResolvedValueOnce(afterRetireA as never);
    vi.mocked(getAppStateSnapshot).mockReturnValue(afterRetireA as never);
    vi.mocked(parsePersistedSessionSnapshot).mockReturnValueOnce(null);
    const restoreSnapA = vi.fn();
    const resumeA = vi.spyOn(sessionSwitch, "runResumeSession").mockImplementation(async ({ scope, deps }) => {
      deps.openSession(scope);
      return true;
    });
    const shellA = createShellStore("offline");
    await startAppBoot({
      appStore: {
        actions: {
          setSidecarStatus: vi.fn(),
          restoreSessionChatSnapshot: restoreSnapA,
          resetChatForSessionSwitch: vi.fn(),
        },
      } as never,
      projects: {
        seedFromSnapshot: vi.fn(),
        byId: (id: string) => (id === "proj-1" ? { id } : undefined),
        state: { registry: loaded(null), projects: [] },
      } as never,
      recents: {
        load: vi.fn().mockResolvedValue(undefined),
        state: { recents: afterRetireA.recents },
      } as never,
      shell: shellA,
    }, new AbortController().signal);
    await vi.waitFor(() => expect(resumeA).toHaveBeenCalledOnce());
    expect(restoreSnapA).not.toHaveBeenCalled();
    expect(resumeA.mock.calls[0]?.[0].scope).toEqual({ projectId: "proj-1", sessionId: "sess-c" });

    // Outcome 2: After retiring B cleared snapshot B while preserving selection A,
    // cold boot restores A without painting B.
    resumeA.mockClear();
    const afterRetireB = {
      version: 1 as const,
      recents: [{ projectId: "proj-1", sessionId: "sess-c", title: "C" }],
      lastActiveProjectId: "proj-1",
      lastActiveSessionId: "sess-a",
      lastSessionSnapshot: undefined,
    };
    vi.mocked(loadSharedAppState).mockResolvedValueOnce(afterRetireB as never);
    vi.mocked(getAppStateSnapshot).mockReturnValue(afterRetireB as never);
    vi.mocked(parsePersistedSessionSnapshot).mockReturnValueOnce(null);
    const restoreSnapB = vi.fn();
    const shellB = createShellStore("offline");
    await startAppBoot({
      appStore: {
        actions: {
          setSidecarStatus: vi.fn(),
          restoreSessionChatSnapshot: restoreSnapB,
          resetChatForSessionSwitch: vi.fn(),
        },
      } as never,
      projects: {
        seedFromSnapshot: vi.fn(),
        byId: (id: string) => (id === "proj-1" ? { id } : undefined),
        state: { registry: loaded(null), projects: [] },
      } as never,
      recents: {
        load: vi.fn().mockResolvedValue(undefined),
        state: { recents: afterRetireB.recents },
      } as never,
      shell: shellB,
    }, new AbortController().signal);
    await vi.waitFor(() => expect(resumeA).toHaveBeenCalledOnce());
    expect(restoreSnapB).not.toHaveBeenCalled();
    expect(resumeA.mock.calls[0]?.[0].scope).toEqual({ projectId: "proj-1", sessionId: "sess-a" });
  });

  it("reconcileBootScope separates permanent session_not_found from transient errors", async () => {
    const scope = { projectId: "proj-1", sessionId: "sess-a" };
    const bootState = {
      version: 1 as const,
      recents: [],
      lastActiveProjectId: scope.projectId,
      lastActiveSessionId: scope.sessionId,
      lastSessionSnapshot: { scope },
    };
    const persisted = {
      scope,
      session: { id: scope.sessionId, project_id: scope.projectId, workspace_path: "/tmp/proj-1" },
    };

    // Case 1: Permanent session_not_found invokes handleSessionGone + scope-aware forget and evicts.
    vi.mocked(loadSharedAppState).mockResolvedValueOnce(bootState as never);
    vi.mocked(getAppStateSnapshot).mockReturnValue(bootState as never);
    vi.mocked(parsePersistedSessionSnapshot).mockReturnValueOnce(persisted as never);
    const reconcileSpy = vi.spyOn(sessionReconcile, "reconcileActiveScope").mockRejectedValueOnce(
      new LycaonApiError("gone", 404, "session_not_found"),
    );
    const shellGone = createShellStore("offline");
    const resetGone = vi.fn();
    await startAppBoot({
      appStore: {
        state: { currentSession: persisted.session },
        actions: {
          setSidecarStatus: vi.fn(),
          restoreSessionChatSnapshot: vi.fn(),
          beginSessionResumeSwitch: vi.fn(),
          resetChatForSessionSwitch: resetGone,
        },
      } as never,
      projects: {
        seedFromSnapshot: vi.fn(),
        byId: (id: string) => (id === scope.projectId ? { id } : undefined),
        state: { registry: loaded(null), projects: [] },
      } as never,
      recents: { load: vi.fn().mockResolvedValue(undefined), state: { recents: [] } } as never,
      shell: shellGone,
    }, new AbortController().signal);
    await vi.waitFor(() => expect(resetGone).toHaveBeenCalledOnce());
    expect(handleSessionGone).toHaveBeenCalledWith(scope);
    expect(forgetPersistedLastSessionSnapshot).toHaveBeenCalledWith(scope);
    expect(shellGone.state.foreground).toBeNull();

    // Case 2: Transient reconcile error resets live stage without erasing persisted selection.
    vi.mocked(handleSessionGone).mockClear();
    vi.mocked(forgetPersistedLastSessionSnapshot).mockClear();
    vi.mocked(loadSharedAppState).mockResolvedValueOnce(bootState as never);
    vi.mocked(getAppStateSnapshot).mockReturnValue(bootState as never);
    vi.mocked(parsePersistedSessionSnapshot).mockReturnValueOnce(persisted as never);
    reconcileSpy.mockRejectedValueOnce(new Error("transient timeout"));
    const shellTransient = createShellStore("offline");
    const resetTransient = vi.fn();
    await startAppBoot({
      appStore: {
        state: { currentSession: persisted.session },
        actions: {
          setSidecarStatus: vi.fn(),
          restoreSessionChatSnapshot: vi.fn(),
          beginSessionResumeSwitch: vi.fn(),
          resetChatForSessionSwitch: resetTransient,
        },
      } as never,
      projects: {
        seedFromSnapshot: vi.fn(),
        byId: (id: string) => (id === scope.projectId ? { id } : undefined),
        state: { registry: loaded(null), projects: [] },
      } as never,
      recents: { load: vi.fn().mockResolvedValue(undefined), state: { recents: [] } } as never,
      shell: shellTransient,
    }, new AbortController().signal);
    await vi.waitFor(() => expect(resetTransient).toHaveBeenCalledOnce());
    expect(handleSessionGone).not.toHaveBeenCalled();
    expect(forgetPersistedLastSessionSnapshot).not.toHaveBeenCalled();
    expect(shellTransient.state.activeProjectId).toBeNull();
  });

  it("restoreLastActiveProject clears missing project atomically and invokes scope-aware onSessionNotFound", async () => {
    // Missing project clears all persisted boot selection slices atomically.
    const goneState = {
      version: 1 as const,
      recents: [],
      lastActiveProjectId: "gone-proj",
      lastActiveSessionId: "sess-x",
    };
    vi.mocked(loadSharedAppState).mockResolvedValueOnce(goneState as never);
    vi.mocked(getAppStateSnapshot).mockReturnValue(goneState as never);
    vi.mocked(parsePersistedSessionSnapshot).mockReturnValueOnce(null);
    const shellGone = createShellStore("offline");
    await startAppBoot({
      appStore: { actions: { setSidecarStatus: vi.fn() } } as never,
      projects: {
        seedFromSnapshot: vi.fn(),
        byId: () => undefined,
        state: { registry: loaded(null), projects: [] },
      } as never,
      recents: { load: vi.fn().mockResolvedValue(undefined), state: { recents: [] } } as never,
      shell: shellGone,
    }, new AbortController().signal);
    await vi.waitFor(() =>
      expect(persistAppState).toHaveBeenCalledWith({
        lastActiveProjectId: undefined,
        lastActiveSessionId: undefined,
        lastSessionSnapshot: undefined,
      }),
    );

    // Existing project with missing saved session invokes onSessionNotFound cleanly.
    vi.mocked(handleSessionGone).mockClear();
    vi.mocked(forgetPersistedLastSessionSnapshot).mockClear();
    const savedState = {
      version: 1 as const,
      recents: [],
      lastActiveProjectId: "proj-1",
      lastActiveSessionId: "sess-missing",
    };
    vi.mocked(loadSharedAppState).mockResolvedValueOnce(savedState as never);
    vi.mocked(getAppStateSnapshot).mockReturnValue(savedState as never);
    vi.mocked(parsePersistedSessionSnapshot).mockReturnValueOnce(null);
    const resumeSpy = vi.spyOn(sessionSwitch, "runResumeSession").mockImplementationOnce(async ({ scope, onSessionNotFound }) => {
      await onSessionNotFound?.(scope);
      return false;
    });
    const shellMissing = createShellStore("offline");
    await startAppBoot({
      appStore: { actions: { setSidecarStatus: vi.fn() } } as never,
      projects: {
        seedFromSnapshot: vi.fn(),
        byId: (id: string) => (id === "proj-1" ? { id } : undefined),
        state: { registry: loaded(null), projects: [] },
      } as never,
      recents: { load: vi.fn().mockResolvedValue(undefined), state: { recents: [] } } as never,
      shell: shellMissing,
    }, new AbortController().signal);
    await vi.waitFor(() => expect(resumeSpy).toHaveBeenCalledOnce());
    expect(handleSessionGone).toHaveBeenCalledWith({ projectId: "proj-1", sessionId: "sess-missing" });
    expect(forgetPersistedLastSessionSnapshot).toHaveBeenCalledWith({ projectId: "proj-1", sessionId: "sess-missing" });
  });

  it("skips project hydration on incompatible attachOnly handshake and preserves offline mount on rejected handshake", async () => {
    try {
      // Incompatible attachOnly host: waitForKnownBackendHandshake resolves false while incompatibleHost() is set.
      vi.mocked(readSidecarInfo).mockResolvedValueOnce({
        baseUrl: "http://127.0.0.1:1234",
        apiToken: "incompat-tok",
      });
      vi.mocked(attachKnownBackend).mockReturnValueOnce({} as never);
      let resolveIncompat!: (ok: boolean) => void;
      vi.mocked(waitForKnownBackendHandshake).mockImplementationOnce(
        () => new Promise<boolean>((resolve) => { resolveIncompat = resolve; }),
      );
      const incompatProjects = {
        seedFromSnapshot: vi.fn(),
        hydrate: vi.fn().mockResolvedValue(undefined),
        byId: vi.fn(),
        state: { registry: unloaded<null>(), projects: [] },
      };
      const bootIncompat = startAppBoot({
        appStore: { actions: { setSidecarStatus: vi.fn() } } as never,
        projects: incompatProjects as never,
        recents: { load: vi.fn().mockResolvedValue(undefined), state: { recents: [] } } as never,
        shell: createShellStore("offline"),
        attachOnly: true,
      }, new AbortController().signal);
      await vi.waitFor(() => expect(waitForKnownBackendHandshake).toHaveBeenCalledOnce());
      expect(incompatProjects.hydrate).not.toHaveBeenCalled();

      noteHostInfo(testHostInfo({ contract_version: "99.0.0" }));
      resolveIncompat(false);
      await bootIncompat;
      expect(incompatProjects.hydrate).not.toHaveBeenCalled();

      // Rejected attachOnly handshake: incompatibleHost() is cleared, so offline mount hydrates safely.
      resetHostIdentityForTest(null);
      vi.mocked(readSidecarInfo).mockResolvedValueOnce({
        baseUrl: "http://127.0.0.1:1235",
        apiToken: "rejected-tok",
      });
      vi.mocked(attachKnownBackend).mockReturnValueOnce({} as never);
      vi.mocked(waitForKnownBackendHandshake).mockResolvedValueOnce(false);
      const offlineProjects = {
        seedFromSnapshot: vi.fn(),
        hydrate: vi.fn().mockResolvedValue(undefined),
        byId: vi.fn(),
        state: { registry: unloaded<null>(), projects: [] },
      };
      await startAppBoot({
        appStore: { actions: { setSidecarStatus: vi.fn() } } as never,
        projects: offlineProjects as never,
        recents: { load: vi.fn().mockResolvedValue(undefined), state: { recents: [] } } as never,
        shell: createShellStore("offline"),
        attachOnly: true,
      }, new AbortController().signal);
      expect(offlineProjects.hydrate).toHaveBeenCalledOnce();
    } finally {
      resetHostIdentityForTest(null);
    }
  });
});
