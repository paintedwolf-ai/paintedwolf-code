import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setChatTabRailBindings } from "../../chat/composer/chat-tab-rail-bindings.ts";
import type { RoutedReturn } from "../../shell/routed-return.ts";
import type { ActiveChat } from "../../shell/stage-scope.ts";
import type { Nav } from "./shell-navigation-state.ts";
import { createShellWorkspaceContext } from "./shell-workspace-context.ts";

const registry = vi.hoisted(() => ({
  visible: false,
  collapsed: false,
  source: null as { projectId: string; path: string; line: number } | null,
  placement: "titlebar" as "titlebar" | "stage",
}));
const sourceReturns = vi.hoisted(() => ({ clear: vi.fn(), returnTo: vi.fn(async () => true) }));
vi.mock("../../files/source/source-return.ts", () => ({
  sourceReturn: () => registry.source,
  clearSourceReturn: sourceReturns.clear,
  returnToSource: sourceReturns.returnTo,
}));
vi.mock("../../platform/windows/workspace-view-registry.ts", () => ({
  setCurrentWorkspaceContexts: vi.fn(),
  workspaceContextEqual: (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b),
  workspaceContextIsOpen: () => registry.visible,
}));
vi.mock("../../shell/workspace-layout.ts", () => ({ hiddenSplitPanePref: () => registry.collapsed ? "conversation" : null }));
vi.mock("../stage/stage-registry.tsx", () => ({
  stageLabelFor: (id: string) => id,
  stageDefinition: () => ({ backPlacement: registry.placement }),
}));

function fixture() {
  let chat: ActiveChat | null = { projectId: "project", sessionId: "previous" };
  const [foreground, setForeground] = createSignal<Nav>("files");
  const [conversation, setConversation] = createSignal(true);
  const [split, setSplit] = createSignal(true);
  const [routedReturn] = createSignal<RoutedReturn<Nav> | null>({ stage: "files", from: "projects" });
  const showConversation = vi.fn(async () => true);
  const claim = vi.fn();
  const readProject = vi.fn(() => "project");
  const closeDrawer = vi.fn();
  const reopenFiles = vi.fn();
  const controller = createRoot(() => createShellWorkspaceContext({
    activeProjectId: readProject,
    presentedChat: () => chat,
    activeChat: () => ({ projectId: "project", sessionId: "next" }),
    projectPresentation: () => ({ projectId: "project", opening: false, ready: { identity: true, mounted: true, open: true } }),
    conversationShown: conversation,
    splitColumns: () => ({ conversation: conversation(), stage: true }),
    stageColumnStageId: () => "files",
    stageSurfaceShown: () => true,
    nav: foreground,
    setNav: setForeground,
    routedReturn,
    splitLive: split,
    showConversation,
    splitFitClaim: { claim },
    stageHandoff: () => "files",
    closeDrawer,
    reopenFiles,
  }));
  return {
    controller, readProject, showConversation, claim, closeDrawer, reopenFiles,
    setPresented: (value: ActiveChat | null) => { chat = value; },
    hideConversation: () => { flush(() => setConversation(false)); },
    singleView: () => { flush(() => setSplit(false)); },
    foreground,
  };
}

describe("shell workspace context", () => {
  beforeEach(() => {
    registry.visible = false;
    registry.collapsed = false;
    registry.source = null;
    registry.placement = "titlebar";
  });

  it("publishes initial presentation and keeps the outgoing chat visible during handoff", () => {
    const f = fixture();
    expect(f.readProject).toHaveBeenCalledOnce();
    expect(f.controller.shownWorkspaceContexts()).toEqual([
      { kind: "session", projectId: "project", sessionId: "previous" },
      { kind: "stage", projectId: "project", stageId: "files" },
    ]);
    f.setPresented(null);
    expect(f.controller.shownWorkspaceContexts()[0]).toEqual({ kind: "session", projectId: "project", sessionId: "next" });
  });

  it("omits hidden conversation context and claims room when returning to it", () => {
    const f = fixture();
    f.hideConversation();
    expect(f.controller.shownWorkspaceContexts()).toEqual([{ kind: "stage", projectId: "project", stageId: "files" }]);
    f.controller.backFor("files", "files-back")!.onBack();
    flush();
    expect(f.foreground()).toBe("projects");
    expect(f.claim).toHaveBeenCalledOnce();
    expect(f.showConversation).not.toHaveBeenCalled();
  });

  it("restores a collapsed conversation before considering a width claim", () => {
    const f = fixture();
    f.hideConversation();
    registry.collapsed = true;
    f.controller.backFor("files", "files-back")!.onBack();
    expect(f.showConversation).toHaveBeenCalledOnce();
    expect(f.claim).not.toHaveBeenCalled();
  });

  it("hides routed return when its origin is already visible in another view", () => {
    const f = fixture();
    registry.visible = true;
    expect(f.controller.backFor("files", "files-back")).toBeNull();
    expect(f.controller.backFor("settings", "settings-back")).toBeNull();
  });

  it("places each stage's back chip where the registry declares it", () => {
    const f = fixture();
    expect(f.controller.titlebarBack()).toMatchObject({ testId: "files-back" });
    expect(f.controller.stageBack("files")).toBeNull();
    registry.placement = "stage";
    expect(f.controller.titlebarBack()).toBeNull();
    expect(f.controller.stageBack("files")).toMatchObject({ testId: "files-back" });
  });

  it("lets a source return outrank every stage back chip and reopen Files once it lands", async () => {
    const f = fixture();
    registry.source = { projectId: "project", path: "src/a.ts", line: 4 };
    const back = f.controller.titlebarBack();
    expect(back).toMatchObject({ label: "Back to src/a.ts:4", testId: "line-facts-back" });
    registry.placement = "stage";
    expect(f.controller.stageBack("files")).toBeNull();
    back!.onBack();
    expect(f.closeDrawer).toHaveBeenCalledOnce();
    await vi.waitFor(() => expect(f.reopenFiles).toHaveBeenCalledOnce());
  });

  describe("session tabs in the stage title bar", () => {
    const claim = {};
    const serveTabsFrom = (sessionId: string) =>
      flush(() => setChatTabRailBindings({ sessionId } as never, claim));
    afterEach(() => flush(() => setChatTabRailBindings(null, claim)));

    it("carries the presented session's tabs only while its conversation is off screen", () => {
      const f = fixture();
      serveTabsFrom("previous");
      expect(f.controller.stageTabs.sessionId()).toBeNull();
      f.hideConversation();
      expect(f.controller.stageTabs.sessionId()).toBe("previous");
    });

    it("carries nothing while another session's chat serves the tab actions", () => {
      const f = fixture();
      serveTabsFrom("other");
      f.hideConversation();
      expect(f.controller.stageTabs.sessionId()).toBeNull();
    });

    it("restores a collapsed split conversation for an action that continues there", () => {
      const f = fixture();
      f.hideConversation();
      registry.collapsed = true;
      f.controller.stageTabs.showConversation();
      expect(f.showConversation).toHaveBeenCalledOnce();
      expect(f.foreground()).toBe("files");
    });

    it("claims room for a split conversation the narrow window dropped", () => {
      const f = fixture();
      f.hideConversation();
      f.controller.stageTabs.showConversation();
      expect(f.claim).toHaveBeenCalledOnce();
      expect(f.showConversation).not.toHaveBeenCalled();
    });

    it("navigates to the chat in single view", () => {
      const f = fixture();
      f.singleView();
      f.controller.stageTabs.showConversation();
      flush();
      expect(f.foreground()).toBe("projects");
      expect(f.showConversation).not.toHaveBeenCalled();
    });
  });

  it("offers no source return for another project", () => {
    const f = fixture();
    registry.source = { projectId: "other", path: "src/a.ts", line: 4 };
    expect(f.controller.sourceBack()).toBeNull();
  });
});
