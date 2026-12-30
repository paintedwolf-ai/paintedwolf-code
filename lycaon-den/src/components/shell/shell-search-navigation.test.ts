// @vitest-environment jsdom
import { createRoot, createSignal } from "solid-js";
import { describe, expect, it, vi, onTestFinished } from "vitest";
import { createShellStore } from "../../store/shell-store.ts";
import { createShellSearchNavigation } from "./shell-search-navigation.ts";

const reportError = vi.fn();
vi.mock("../../platform/connection/app-connection.ts", () => ({
  noticeReporterFor: () => ({ reportError }),
}));
const revealChickletMock = vi.fn(async (..._args: unknown[]) => "revealed" as const);
vi.mock("../../chat/transcript/presentation/transcript-reveal.ts", () => ({
  revealChicklet: (...args: unknown[]) => revealChickletMock(...args),
}));

describe("shell search navigation", () => {
  it("waits for session restoration before revealing worker evidence", async () => {
    let finish!: () => void;
    const restoring = new Promise<void>((resolve) => { finish = resolve; });
    const shell = createShellStore("connected");
    const recent = { projectId: "project", sessionId: "session", title: "A chat" };
    const resumeSession = vi.fn(() => restoring);
    const openWorkers = vi.fn();
    const showProjects = vi.fn();
    const navigation = createRoot((dispose) => {
      onTestFinished(dispose);
      return createShellSearchNavigation({
      shell, recents: { state: { recents: [recent] } } as never, closeSearch: vi.fn(), closeLauncher: vi.fn(),
      showProjects, openProject: vi.fn(), resumeSession, openWorkers, openWorklog: vi.fn(),
      projects: { state: { projects: [] } } as never, activeProject: () => undefined,
      setNav: vi.fn(), attentionIndex: () => new Map(), securityScannersFeatureOn: () => true,
      routeToStage: vi.fn(), selectSettingsSection: vi.fn(), openSettings: vi.fn(),
      openStageWithPlacement: vi.fn(), openConfiguration: vi.fn(), goHome: vi.fn(),
    });
    });
    const pending = navigation.navigateFromSearch({
      projectId: "project", sessionId: "session",
      reveal: { chicklet: "tool", anchorId: "tool", worker: { workerId: "worker", childSessionId: "child" } },
    });
    expect(resumeSession).toHaveBeenCalledWith(recent, expect.objectContaining({ stageSwitchDone: true }));
    expect(showProjects).toHaveBeenCalledOnce();
    expect(openWorkers).not.toHaveBeenCalled();
    finish();
    await pending;
    await Promise.resolve();
    expect(openWorkers).toHaveBeenCalledWith("worker", { scrollTo: "evidence" });
  });

  it("does not open worklog, worker drawer, or reveal when search navigation is superseded", async () => {
    let finishFirst!: () => void;
    let finishSecond!: () => void;
    const shell = createShellStore("connected");
    const resumeSession = vi.fn()
      .mockImplementationOnce(() => new Promise<void>((resolve) => { finishFirst = resolve; }))
      .mockImplementationOnce(() => new Promise<void>((resolve) => { finishSecond = resolve; }));
    const openWorkers = vi.fn();
    const openWorklog = vi.fn();
    const navigation = createRoot((dispose) => {
      onTestFinished(dispose);
      return createShellSearchNavigation({
        shell,
        recents: { state: { recents: [] } } as never,
        closeSearch: vi.fn(),
        closeLauncher: vi.fn(),
        showProjects: vi.fn(),
        openProject: vi.fn(),
        resumeSession,
        openWorkers,
        openWorklog,
        projects: { state: { projects: [] } } as never,
        activeProject: () => undefined,
        setNav: vi.fn(),
        attentionIndex: () => new Map(),
        securityScannersFeatureOn: () => true,
        routeToStage: vi.fn(),
        selectSettingsSection: vi.fn(),
        openSettings: vi.fn(),
        openStageWithPlacement: vi.fn(),
        openConfiguration: vi.fn(),
        goHome: vi.fn(),
      });
    });

    const first = navigation.navigateFromSearch({
      projectId: "p1",
      sessionId: "s1",
      openWorklog: true,
      reveal: { chicklet: "tool", anchorId: "t1", worker: { workerId: "w1", childSessionId: "c1" } },
    });
    const second = navigation.navigateFromSearch({
      projectId: "p2",
      sessionId: "s2",
    });

    finishSecond();
    await second;
    finishFirst();
    await first;
    await Promise.resolve();
    await Promise.resolve();

    expect(openWorklog).not.toHaveBeenCalled();
    expect(openWorkers).not.toHaveBeenCalled();
  });

  it("skips drawer and stale reveal errors when active chat changes during search navigation", async () => {
    reportError.mockClear();
    revealChickletMock.mockReset();
    let finishResume!: () => void;
    const [chat, setChat] = createSignal<{ projectId: string; sessionId: string } | null>({
      projectId: "p1",
      sessionId: "s1",
    });
    const shell = createShellStore("connected");
    const resumeSession = vi.fn(
      () => new Promise<void>((resolve) => { finishResume = resolve; }),
    );
    const openWorkers = vi.fn();
    const openWorklog = vi.fn();
    const navigation = createRoot((dispose) => {
      onTestFinished(dispose);
      return createShellSearchNavigation({
        shell,
        recents: { state: { recents: [] } } as never,
        closeSearch: vi.fn(),
        closeLauncher: vi.fn(),
        showProjects: vi.fn(),
        openProject: vi.fn(),
        resumeSession,
        openWorkers,
        openWorklog,
        projects: { state: { projects: [] } } as never,
        activeProject: () => undefined,
        activeChat: chat as never,
        setNav: vi.fn(),
        attentionIndex: () => new Map(),
        securityScannersFeatureOn: () => true,
        routeToStage: vi.fn(),
        selectSettingsSection: vi.fn(),
        openSettings: vi.fn(),
        openStageWithPlacement: vi.fn(),
        openConfiguration: vi.fn(),
        goHome: vi.fn(),
      });
    });

    const pending = navigation.navigateFromSearch({
      projectId: "p1",
      sessionId: "s1",
      openWorklog: true,
      reveal: { chicklet: "message", anchorId: "m1" },
    });
    setChat({ projectId: "p2", sessionId: "s2" });
    finishResume();
    await pending;
    await Promise.resolve();
    await Promise.resolve();

    expect(openWorklog).not.toHaveBeenCalled();
    expect(openWorkers).not.toHaveBeenCalled();
    expect(revealChickletMock).not.toHaveBeenCalled();
    expect(reportError).not.toHaveBeenCalled();
  });

  it("derives AI provider search keywords from host provider kinds and instances", () => {
    const shell = createShellStore("connected");
    const navigation = createRoot((dispose) => {
      onTestFinished(dispose);
      return createShellSearchNavigation({
        shell,
        settingsStore: {
          state: {
            providers: [{ kind: "custom-gateway", label: "Work Gateway" }],
            providerKinds: [{ kind: "acme-cloud", label: "Acme Cloud" }],
          },
        } as never,
        recents: { state: { recents: [] } } as never, closeSearch: vi.fn(), closeLauncher: vi.fn(),
        showProjects: vi.fn(), openProject: vi.fn(), resumeSession: vi.fn(), openWorkers: vi.fn(), openWorklog: vi.fn(),
        projects: { state: { projects: [] } } as never, activeProject: () => undefined,
        setNav: vi.fn(), attentionIndex: () => new Map(), securityScannersFeatureOn: () => true,
        routeToStage: vi.fn(), selectSettingsSection: vi.fn(), openSettings: vi.fn(),
        openStageWithPlacement: vi.fn(), openConfiguration: vi.fn(), goHome: vi.fn(),
      });
    });
    const target = navigation.crossbarGotoTargets().find(
      (item) => item.kind === "setting" && item.settingId === "ai-providers",
    );
    expect(target && target.kind === "setting" ? target.keywords : []).toEqual(
      expect.arrayContaining(["api key", "acme-cloud", "acme cloud", "custom-gateway", "work gateway"]),
    );
  });

  it("suppresses worklog and worker reveal when resumeSession is denied or superseded", async () => {
    const shell = createShellStore("connected");
    const openWorklog = vi.fn();
    const openWorkers = vi.fn();
    const resumeSession = vi.fn(async () => false);
    const navigation = createRoot((dispose) => {
      onTestFinished(dispose);
      return createShellSearchNavigation({
        shell, recents: { state: { recents: [] } } as never, closeSearch: vi.fn(), closeLauncher: vi.fn(),
        showProjects: vi.fn(), openProject: vi.fn(), resumeSession, openWorkers, openWorklog,
        projects: { state: { projects: [] } } as never, activeProject: () => undefined,
        setNav: vi.fn(), attentionIndex: () => new Map(), securityScannersFeatureOn: () => true,
        routeToStage: vi.fn(), selectSettingsSection: vi.fn(), openSettings: vi.fn(),
        openStageWithPlacement: vi.fn(), openConfiguration: vi.fn(), goHome: vi.fn(),
      });
    });

    await navigation.navigateFromSearch({
      projectId: "p1",
      sessionId: "s-denied",
      openWorklog: true,
      reveal: { chicklet: "tool", anchorId: "t1", worker: { workerId: "w1", childSessionId: "c1" } },
    });
    await Promise.resolve();
    expect(openWorklog).not.toHaveBeenCalled();
    expect(openWorkers).not.toHaveBeenCalled();

    // Current-intent positive control: admitted resume opens worklog and worker reveal
    resumeSession.mockResolvedValueOnce(true);
    await navigation.navigateFromSearch({
      projectId: "p1",
      sessionId: "s-admitted",
      openWorklog: true,
      reveal: { chicklet: "tool", anchorId: "t2", worker: { workerId: "w2", childSessionId: "c2" } },
    });
    await Promise.resolve();
    expect(openWorklog).toHaveBeenCalledTimes(1);
    expect(openWorkers).toHaveBeenCalledWith("w2", { scrollTo: "evidence" });
  });
});
