import { render, waitFor } from "@solidjs/testing-library";
import { createEffect, createStore, flush } from "solid-js";
import type { ComponentProps } from "@solidjs/web";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { Shell } from "./Shell.tsx";
import type { LycaonClient } from "../../api/client.ts";
import type { CLIOpenEvent } from "../../api/types.ts";
import type { ItemWindowView } from "../../platform/windows/item-windows.ts";
import { invokeCommand } from "../../shortcuts/dispatcher.ts";
import { demoSession } from "../../chat/test/session-msw-fixtures.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { createProjectsStore } from "../../store/projects-store.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { createSettingsStore } from "../../store/settings-store.ts";
import { createCostStore } from "../../store/cost-store.ts";
import { createNoticeStore } from "../../notices/notice-store.ts";
import { openRunningStage } from "../../platform/navigation/open-running.ts";
import type { WorkspaceSidebar } from "./WorkspaceSidebar.tsx";
import type { WorkspaceStage } from "./WorkspaceStage.tsx";
import type { WorkspaceOverlays } from "./WorkspaceOverlays.tsx";
import type { ChatWorkspace } from "./ChatWorkspace.tsx";
const seams = vi.hoisted(() => ({
  sidebar: null as unknown as ComponentProps<typeof WorkspaceSidebar>,
  stages: new Map<string, ComponentProps<typeof WorkspaceStage>>(),
  overlays: null as unknown as ComponentProps<typeof WorkspaceOverlays>,
  chat: null as unknown as ComponentProps<typeof ChatWorkspace>,
  client: null as LycaonClient | null,
  cliOpen: null as ((event: CLIOpenEvent) => void) | null,
  focusApp: vi.fn(),
  itemWindows: [] as ItemWindowView[],
  focusItem: vi.fn(),
}));
vi.mock("./WorkspaceSidebar.tsx", () => ({ WorkspaceSidebar: (p: typeof seams.sidebar) => { createEffect(() => ({ ...p }), (next) => { seams.sidebar = next; }); return <div data-testid="sidebar-boundary" />; } }));
vi.mock("./WorkspaceStage.tsx", () => ({ WorkspaceStage: (p: ComponentProps<typeof WorkspaceStage>) => { createEffect(() => ({ ...p }), (next) => { seams.stages.set(next.surfaceKey, next); }); return <div data-testid={`stage-${p.surfaceKey}`} />; } }));
vi.mock("./WorkspaceOverlays.tsx", () => ({ WorkspaceOverlays: (p: typeof seams.overlays) => { createEffect(() => ({ ...p }), (next) => { seams.overlays = next; }); return null; } }));
vi.mock("./ChatWorkspace.tsx", () => ({ ChatWorkspace: (p: typeof seams.chat) => { createEffect(() => ({ ...p }), (next) => { seams.chat = next; }); return <div data-testid="chat-boundary" />; } }));
vi.mock("../../platform/runtime.ts", async (original) => ({ ...(await original<typeof import("../../platform/runtime.ts")>()), isTauriRuntime: () => false, usesCustomWindowChrome: () => false, tauriDragRegionProps: () => ({}) }));
vi.mock("../../platform/connection/app-connection.ts", async (original) => ({ ...(await original<typeof import("../../platform/connection/app-connection.ts")>()),
  getLycaonClient: () => seams.client, projectEventsAreSubscribed: () => true,
  subscribeProjectEvents: () => undefined, waitForProjectEvents: async () => true,
  onCLIOpenEvent: (receive: (event: CLIOpenEvent) => void) => {
    seams.cliOpen = receive;
    return () => { if (seams.cliOpen === receive) seams.cliOpen = null; };
  },
  noticeReporterFor: () => ({ reportError: vi.fn(), publish: vi.fn() }) }));
vi.mock("../../chat/session/session-lifecycle.ts", async (original) => ({
  ...await original<typeof import("../../chat/session/session-lifecycle.ts")>(),
  enrichCreatedSession: async () => undefined,
  refreshCreatedSessionBoard: async () => undefined,
}));
vi.mock("../../contributions/contribution-store.ts", async (original) => ({ ...(await original<typeof import("../../contributions/contribution-store.ts")>()), contributionFrameReady: () => true }));
vi.mock("../../settings/system/onboarding-prefs.ts", () => ({ localModelPromptHandled: () => true, firstRunSetupCompletedPref: () => true, onboardingPrefsReady: () => true }));
vi.mock("../../platform/windows/window-chrome.ts", async (original) => ({ ...(await original<typeof import("../../platform/windows/window-chrome.ts")>()), windowFocused: () => true,
  focusAppWindow: seams.focusApp, widenWindowBy: vi.fn(async () => "claimed") }));
vi.mock("../../platform/windows/item-windows.ts", async (original) => ({
  ...(await original<typeof import("../../platform/windows/item-windows.ts")>()),
  itemWindowViews: () => seams.itemWindows, focusItemWindow: seams.focusItem,
}));

async function mountShell() {
  seams.stages.clear();
  const appStore = createAppStore(); const shell = createShellStore("connected");
  const projects = createProjectsStore(() => null, { onProjectEvent: () => () => undefined });
  projects.load([
    { id: "project", name: "Garden", roots: [{ id: "root", path: "/garden", is_primary: true }] },
    { id: "orchard", name: "Orchard", roots: [{ id: "orchard-root", path: "/orchard", is_primary: true }] },
  ] as never);
  const recents = createRecentsStore(); await recents.load();
  const [inventory] = createStore({ projectId: "project", loaded: true, rows: [], sort: "recent", rowsSort: "recent", total: 0 });
  const projectSessions = { state: inventory, setProject: vi.fn(), setSort: vi.fn(), refresh: vi.fn(async () => undefined),
    insertRow: vi.fn(), removeRow: vi.fn(), applyRowPatches: vi.fn(), nextPinRank: () => 1, pinnedIds: () => [] };
  appStore.actions.setCurrentSession({ id: "session", project_id: "project", status: "idle", workspace_path: "/garden" } as never);
  appStore.actions.installTranscriptBaseline("session", [], 0);
  shell.commitStageScope({ projectId: "project", sessionId: "session" });
  const notices = createNoticeStore();
  const view = render(() => <Shell appStore={appStore} shell={shell} projects={projects} recents={recents}
    projectSessions={projectSessions as never} attention={{ index: () => new Map(), state: { rows: [] } } as never}
    notices={notices} settingsStore={createSettingsStore()} costStore={createCostStore()} />);
  await waitFor(() => expect(seams.sidebar).toBeTruthy());
  return { ...view, appStore, shell, notices };
}

describe("shell composition across navigation", () => {
  beforeEach(() => {
    seams.client = null;
    seams.itemWindows = [];
    seams.focusApp.mockReset();
    seams.focusItem.mockReset();
  });
  it("opens the running stage in the active project, or switches to the requested one first", async () => {
    const { shell } = await mountShell();
    openRunningStage({ projectId: "project" });
    await waitFor(() => expect(seams.stages.has("stage:project:running")).toBe(true));
    expect(shell.state.activeProjectId).toBe("project");
    const createSession = vi.fn(async () => ({
      ...demoSession, id: "orchard-session", project_id: "orchard", workspace_path: "/orchard",
    }));
    seams.client = stubClient({ createSession });
    openRunningStage({ projectId: "orchard" });
    await waitFor(() => expect(seams.stages.has("stage:orchard:running")).toBe(true));
    await waitFor(() => expect(shell.state.foreground?.sessionId).toBe("orchard-session"));
    expect(shell.state.activeProjectId).toBe("orchard");
    expect(createSession).toHaveBeenCalledWith(expect.objectContaining({ project_id: "orchard" }));
  });

  it("routes workspace-local stages, settings, and overlays while retaining the foreground chat", async () => {
    const { shell } = await mountShell();
    await waitFor(() => expect(seams.chat?.chat.sessionId).toBe("session"));
    expect(seams.chat.projectDirForChat()).toBe("/garden");
    seams.sidebar.goToContextStage("files");
    await waitFor(() => expect(seams.stages.has("stage:project:files")).toBe(true));
    expect(shell.state.foreground?.sessionId).toBe("session");
    seams.sidebar.showStage("chats");
    await waitFor(() => expect(seams.stages.has("chats:project")).toBe(true));
    seams.sidebar.openConfiguration();
    await waitFor(() => expect(seams.stages.has("project-config:project")).toBe(true));
    seams.sidebar.openSettings("general");
    await waitFor(() => expect(seams.stages.has("settings")).toBe(true));
    const settings = seams.stages.get("settings")!;
    flush(settings.openProjectTrustSettings);
    expect(settings.navigation.advancedInitialTab()).toBe("project_trust");
    flush(settings.openExtensionsSettings); expect(settings.navigation.settingsSection()).toBe("extensions");
    flush(seams.overlays.openKeyboardSettings); expect(settings.navigation.generalInitialTab()).toBe("keyboard");
    flush(() => seams.overlays.setLauncherOpen(true)); expect(seams.overlays.launcherOpen()).toBe(true);
    flush(() => seams.overlays.setHelpOpen(true)); expect(seams.overlays.helpOpen()).toBe(true);
    flush(seams.sidebar.goHome); expect(shell.state.activeProjectId).toBeNull();
    await waitFor(() => expect(seams.stages.has("home")).toBe(true));
  });

  it("focuses the window and routes CLI opens and new folders through the mounted shell", async () => {
    const { shell, unmount } = await mountShell();
    const createSession = vi.fn(async (request: { project_id?: string }) => ({
      ...demoSession,
      id: request.project_id === "orchard" ? "orchard-session" : "external-session",
      project_id: request.project_id!,
      workspace_path: request.project_id === "orchard" ? "/orchard" : "/external",
    }));
    const detectFolder = vi.fn(async () => ({
      path: "/external", project_id: "orchard",
      projects: [{ id: "orchard", name: "Orchard", roots: [], is_single_root: true }],
    }));
    const createProject = vi.fn(async () => ({
      id: "external", name: "External", roots: [{ id: "external-root", path: "/external", is_primary: true }],
    }));
    seams.client = stubClient({ createSession, detectFolder, createProject });
    await waitFor(() => expect(seams.cliOpen).toBeTypeOf("function"));

    seams.cliOpen!({ action: "open", project_id: "orchard", path: "/orchard/subdir" });
    await waitFor(() => expect(shell.state.foreground?.sessionId).toBe("orchard-session"));
    expect(seams.focusApp).toHaveBeenCalledOnce();
    expect(detectFolder).not.toHaveBeenCalled();

    seams.cliOpen!({ action: "create", path: "/external" });
    await waitFor(() => expect(shell.state.foreground?.sessionId).toBe("external-session"));
    expect(seams.focusApp).toHaveBeenCalledTimes(2);
    expect(detectFolder).toHaveBeenCalledWith("/external");
    expect(createProject).toHaveBeenCalledExactlyOnceWith({ roots: [{ path: "/external" }] });

    unmount();
    expect(seams.cliOpen).toBeNull();
  });

  it("routes window shortcuts to the current project's numbered peer views", async () => {
    seams.itemWindows = [
      { label: "files:2", title: "Notes", viewNumber: 2, kind: "file", projectId: "project" },
      { label: "chat:3", title: "Garden", viewNumber: 3, kind: "session", projectId: "project" },
      { label: "chat:4", title: "Orchard", viewNumber: 4, kind: "session", projectId: "orchard" },
    ];
    const { unmount } = await mountShell();

    expect(invokeCommand("view.jump3")).toBe("ran");
    expect(seams.focusItem).toHaveBeenLastCalledWith("chat:3");
    expect(invokeCommand("view.switch")).toBe("ran");
    expect(seams.focusItem).toHaveBeenLastCalledWith("files:2");
    expect(invokeCommand("view.jump4")).toBe("ran");
    expect(seams.focusItem).toHaveBeenCalledTimes(2);

    unmount();
    expect(invokeCommand("view.jump3")).toBe("missing");
  });

  it("announces standing notices while idle and stays quiet while a session is live", async () => {
    const { appStore, notices } = await mountShell();
    notices.publish({ code: "probe", title: "t", message: "m" }, { kind: "app" });
    const stack = render(() => <>{seams.chat.notificationStack()}</>);
    expect(stack.getByTestId("notice-rail").getAttribute("aria-live")).toBe("polite");
    appStore.actions.setLLMCallStatus({ call_id: "c1", session_id: "session", provider: "mock", model: "mock", status: "active", tokens: {} } as never);
    await waitFor(() => expect(stack.getByTestId("notice-rail").getAttribute("aria-live")).toBe("off"));
  });
});
