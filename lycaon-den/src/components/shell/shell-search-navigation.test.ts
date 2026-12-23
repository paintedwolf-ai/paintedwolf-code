// @vitest-environment jsdom
import { createRoot } from "solid-js";
import { describe, expect, it, vi, onTestFinished } from "vitest";
import { createShellStore } from "../../store/shell-store.ts";
import { createShellSearchNavigation } from "./shell-search-navigation.ts";

vi.mock("../../platform/connection/app-connection.ts", () => ({
  noticeReporterFor: () => ({ reportError: vi.fn() }),
}));
vi.mock("../../chat/transcript/presentation/transcript-reveal.ts", () => ({ revealChicklet: vi.fn(async () => true) }));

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
});
