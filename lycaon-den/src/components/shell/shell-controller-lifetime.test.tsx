import { render, waitFor } from "@solidjs/testing-library";
import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createShellAttention } from "./shell-attention.ts";
import { createStageAvailability } from "./shell-stage-placement.ts";
import { createShellFocusRequest } from "./shell-commands.ts";
import { createAppStore } from "../../store/app-state.ts";
import { workspacePreparation } from "../../shell/workspace-preparation.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { registerFocusRegion, resetFocusRegionsForTests } from "../../shortcuts/focus-region.ts";

const seams = vi.hoisted(() => ({ seen: vi.fn(), cancelNotifications: vi.fn(async () => undefined), scanners: vi.fn(), focused: true }));
vi.mock("../../platform/connection/app-connection.ts", () => {
  const client = { markSessionSeen: seams.seen, getSecurityScannersSettings: seams.scanners };
  return { getLycaonClient: () => client };
});
vi.mock("../../platform/desktop/notifications.ts", () => ({
  cancelNotificationsForSessions: seams.cancelNotifications,
}));
vi.mock("../../platform/windows/window-chrome.ts", () => ({ windowFocused: () => seams.focused, widenWindowBy: vi.fn(async () => "claimed") }));

afterEach(() => { vi.clearAllMocks(); resetFocusRegionsForTests(); });
describe("shell controller ownership", () => {
  it("marks only a readable conversation and updates MRU from host session state", async () => {
    const shell = createShellStore("connected");
    const appStore = createAppStore();
    const session = { id: "session", project_id: "project", status: "idle", seen_at: "2026-10-11T10:00:00Z" } as never;
    appStore.actions.setCurrentSession(session);
    shell.commitStageScope({ projectId: "project", sessionId: "session" });
    const [shown, setShown] = createSignal(false);
    seams.seen.mockResolvedValue(session);
    let controller!: ReturnType<typeof createShellAttention>;
    const view = render(() => {
      controller = createShellAttention({ shell, appStore, projects: { state: { projects: [{ id: "project", name: "  Garden  " }] } } as never,
        recents: { state: { recents: [
          { projectId: "project", sessionId: "session", title: "Garden chat", lastActivityAt: 3 },
          { projectId: "project", sessionId: "newer", title: "Newer chat", lastActivityAt: 9 },
        ] } } as never,
        attention: { index: () => new Map() } as never, presentedChat: () => ({ projectId: "project", sessionId: "session" }),
        workspaceMounted: () => true, conversationShown: shown });
      return null;
    });
    expect(seams.seen).not.toHaveBeenCalled();
    expect(controller.recentChatEntries()[0]).toMatchObject({ projectId: "project", sessionId: "session" });
    setShown(true);
    await waitFor(() => expect(seams.seen).toHaveBeenCalledWith("session"));
    expect(appStore.state.currentSession?.id).toBe("session");
    seams.seen.mockClear();
    appStore.actions.installTranscriptBaseline("session", [{ id: "m2", ord: 2, seq: 2, role: "user", origin: "user", authority: "user", trust_tier: "trusted", content: "hi", created_at: "t" }], 2, { hasMoreBefore: true });
    await waitFor(() => expect(seams.seen).toHaveBeenCalledTimes(1));
    seams.seen.mockClear();
    appStore.actions.loadTranscriptPage({ edge: "older", beforeMessageId: "m2" }, { messages: [{ id: "m1", ord: 1, seq: 1, role: "user", origin: "user", authority: "user", trust_tier: "trusted", content: "older", created_at: "t" }], watermark: 2, turn_clocks: {}, turn_loads: {} });
    await Promise.resolve();
    expect(seams.seen).not.toHaveBeenCalled();
    flush(() => {
      setShown(false);
      shell.commitStageScope({ projectId: "project", sessionId: "newer" });
    });
    expect(controller.recentChatEntries()[0]).toMatchObject({ projectId: "project", sessionId: "newer" });
    view.unmount(); seams.seen.mockClear();
    setShown(false); setShown(true);
    expect(seams.seen).not.toHaveBeenCalled();
  });

  it("sends no seen or cancel-notifications pair when the seen position has not advanced", async () => {
    const shell = createShellStore("connected");
    const appStore = createAppStore();
    const sessionA = { id: "session-a", project_id: "project", status: "idle", seen_at: "2026-10-11T10:00:00Z" } as never;
    const sessionB = { id: "session-b", project_id: "project", status: "idle", seen_at: "2026-10-11T10:00:00Z" } as never;
    appStore.actions.setCurrentSession(sessionA);
    shell.commitStageScope({ projectId: "project", sessionId: "session-a" });
    const [presented, setPresented] = createSignal({ projectId: "project", sessionId: "session-a" });
    const [shown, setShown] = createSignal(true);
    seams.seen.mockResolvedValue(sessionA);

    const view = render(() => {
      createShellAttention({
        shell,
        appStore,
        projects: { state: { projects: [{ id: "project", name: "Garden" }] } } as never,
        recents: { state: { recents: [] } } as never,
        attention: { index: () => new Map() } as never,
        presentedChat: presented,
        workspaceMounted: () => true,
        conversationShown: shown,
      });
      return null;
    });

    await waitFor(() => expect(seams.cancelNotifications).toHaveBeenCalledWith(["session-a"]));
    appStore.actions.installTranscriptBaseline(
      "session-a",
      [{ id: "m2", ord: 2, seq: 2, role: "user", origin: "user", authority: "user", trust_tier: "trusted", content: "hi", created_at: "t" }],
      2,
      { hasMoreBefore: true },
    );
    await waitFor(() => expect(seams.seen).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(seams.cancelNotifications).toHaveBeenCalledTimes(2));

    seams.seen.mockClear();
    seams.cancelNotifications.mockClear();

    // Hiding/re-showing or loading older history without advancing the watermark sends neither request.
    flush(() => setShown(false));
    flush(() => setShown(true));
    appStore.actions.loadTranscriptPage(
      { edge: "older", beforeMessageId: "m2" },
      { messages: [{ id: "m1", ord: 1, seq: 1, role: "user", origin: "user", authority: "user", trust_tier: "trusted", content: "older", created_at: "t" }], watermark: 2, turn_clocks: {}, turn_loads: {} },
    );
    // Switching away to session-b and returning to session-a at the same watermark does not re-send session-a.
    seams.seen.mockResolvedValueOnce(sessionB);
    flush(() => {
      appStore.actions.setCurrentSession(sessionB);
      setPresented({ projectId: "project", sessionId: "session-b" });
    });
    await waitFor(() => expect(seams.seen).toHaveBeenCalledExactlyOnceWith("session-b"));
    await waitFor(() => expect(seams.cancelNotifications).toHaveBeenCalledExactlyOnceWith(["session-b"]));
    seams.seen.mockClear();
    seams.cancelNotifications.mockClear();

    flush(() => {
      appStore.actions.setCurrentSession(sessionA);
      setPresented({ projectId: "project", sessionId: "session-a" });
    });
    await Promise.resolve();
    expect(seams.seen).not.toHaveBeenCalled();
    expect(seams.cancelNotifications).not.toHaveBeenCalled();

    // Advancing the seen position sends the pair once.
    seams.seen.mockResolvedValueOnce(sessionA);
    appStore.actions.upsertMessage({
      id: "m3",
      ord: 3,
      seq: 3,
      role: "assistant",
      origin: "model",
      authority: "none",
      trust_tier: "trusted",
      content: "done",
      created_at: "t2",
    });
    await waitFor(() => expect(seams.seen).toHaveBeenCalledExactlyOnceWith("session-a"));
    await waitFor(() => expect(seams.cancelNotifications).toHaveBeenCalledExactlyOnceWith(["session-a"]));

    view.unmount();
  });

  it("uses the host feature response and routes away from disabled security", async () => {
    const appStore = createAppStore(); const shell = createShellStore("connected");
    const [nav, setNav] = createSignal<"security" | "projects">("security");
    seams.scanners.mockResolvedValue({ enabled: false });
    let controller!: ReturnType<typeof createStageAvailability>;
    render(() => {
      controller = createStageAvailability({ appStore, shell, nav, setNav: (value) => setNav(value as "security" | "projects") });
      return null;
    });
    await waitFor(() => expect(controller.stageAvailable("security")).toBe(false));
    expect(controller.stageFeatureFlags()).toEqual({ securityScannersEnabled: false });
    flush(() => controller.setSecurityScannersFeature(false));
    expect(nav()).toBe("projects");
    flush(() => controller.setSecurityScannersFeature(true));
    expect(controller.stageAvailable("security")).toBe(true);
  });

  it("keeps the newest host feature response after a project switch", async () => {
    const appStore = createAppStore();
    const shell = createShellStore("connected");
    shell.beginStageSwitch({ projectId: "old", kind: "cross-project" });
    let finishOld!: (response: { enabled: boolean }) => void;
    const old = new Promise<{ enabled: boolean }>((resolve) => { finishOld = resolve; });
    seams.scanners.mockReturnValueOnce(old).mockResolvedValueOnce({ enabled: false });
    let controller!: ReturnType<typeof createStageAvailability>;
    render(() => {
      controller = createStageAvailability({ appStore, shell, nav: () => "projects", setNav: vi.fn() });
      return null;
    });
    expect(seams.scanners).toHaveBeenCalledOnce();
    expect(workspacePreparation("old").pending()).toEqual(["project-stage-features"]);
    shell.beginStageSwitch({ projectId: "new", kind: "cross-project" });
    await waitFor(() => expect(controller.stageAvailable("security")).toBe(false));
    expect(seams.scanners).toHaveBeenCalledTimes(2);
    finishOld({ enabled: true });
    await waitFor(() => expect(workspacePreparation("old").pending()).toEqual([]));
    flush();
    expect(controller.stageAvailable("security")).toBe(false);
  });

  it("waits for a mounted focus region and clears its pending focus request", async () => {
    let setPending!: ReturnType<typeof createShellFocusRequest>;
    let dispose!: () => void;
    createRoot((d) => { dispose = d; setPending = createShellFocusRequest(); });
    const element = document.createElement("textarea"); document.body.append(element);
    setPending("composer"); expect(document.activeElement).not.toBe(element);
    registerFocusRegion("composer", element, {});
    await waitFor(() => expect(document.activeElement).toBe(element));
    element.blur();
    registerFocusRegion("composer", element, {});
    await Promise.resolve(); await Promise.resolve();
    expect(document.activeElement).not.toBe(element);
    dispose(); element.remove();
  });

  it("cancels a queued focus region handoff when the request clears", async () => {
    const { setPending, dispose } = createRoot((dispose) => ({
      setPending: createShellFocusRequest(), dispose,
    }));
    const element = document.createElement("textarea");
    document.body.append(element);
    try {
      flush(() => {
        registerFocusRegion("composer", element, {});
        setPending("composer");
      });
      flush(() => setPending(null));
      await Promise.resolve();
      await Promise.resolve();
      expect(document.activeElement).not.toBe(element);
    } finally {
      dispose();
      element.remove();
    }
  });

});
