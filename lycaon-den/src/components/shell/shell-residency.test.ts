// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ProjectPresentation } from "../../shell/project-presentation.ts";
import type { ActiveChat } from "../../shell/stage-scope.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { chatSessionKey, launchSurfaceKey } from "../../ui/resident-surfaces.ts";
import { createShellResidency } from "./shell-residency.ts";

const CHAT = { projectId: "p1", sessionId: "s1" };
const CHAT_KEY = chatSessionKey("p1", "s1");
const LAUNCH_KEY = launchSurfaceKey("l1");

function mountResidency() {
  const shell = createShellStore("connected");
  const [presentedChat, setPresentedChat] = createSignal<ActiveChat | null>(null);
  const [workspaceOpen, setWorkspaceOpen] = createSignal(false);
  const [workspaceRevealed, setWorkspaceRevealed] = createSignal(false);
  const focusComposer = vi.fn();
  const activeProjectId = () => shell.state.activeProjectId;
  const presentation = (): ProjectPresentation => ({
    projectId: activeProjectId(), opening: false,
    ready: { identity: true, mounted: true, open: workspaceOpen() },
  });
  let residency!: ReturnType<typeof createShellResidency>;
  const dispose = createRoot((d) => {
    residency = createShellResidency({
      shell, activeProjectId, nav: () => "projects", showHome: () => false,
      launchSurface: () => {
        const launch = shell.state.launch;
        return launch ? launchSurfaceKey(launch.launchId) : null;
      },
      placeableStageId: () => null,
      stageColumn: () => ({ splitLive: true, stageId: "files" }),
      showChatTabRail: () => false,
      presentedChat,
      workspaceMounted: () => activeProjectId() != null,
      workspaceOpen, workspaceRevealed,
      projectPresentation: presentation,
      focusComposer,
    });
    return d;
  });
  flush();
  return { shell, residency, setPresentedChat, setWorkspaceOpen, setWorkspaceRevealed, focusComposer, dispose };
}

/** Submits l1, binds it to p1/s1 and makes the bound chat's surface ready. */
function bindAndPrepare(view: ReturnType<typeof mountResidency>) {
  flush(() => view.shell.openLaunch("l1"));
  view.residency.chatStack.markReady(LAUNCH_KEY);
  flush(() => {
    view.shell.bindLaunch("l1", CHAT);
    view.shell.commitStageScope(CHAT);
    view.setPresentedChat(CHAT);
  });
  view.residency.chatStack.markReady(CHAT_KEY);
  flush();
}

let cleanup: (() => void) | undefined;
afterEach(() => {
  cleanup?.();
  cleanup = undefined;
  document.body.replaceChildren();
});

describe("shell residency with a launch subject", () => {
  it("presents a launch in the conversation column beside the split companion", () => {
    const view = mountResidency();
    cleanup = view.dispose;
    flush(() => view.shell.openLaunch("l1"));
    view.residency.chatStack.markReady(LAUNCH_KEY);
    flush();
    expect(view.residency.chatStack.displayed()).toBe(LAUNCH_KEY);
    expect(view.residency.launchPresented()).toBe(true);
    expect(view.residency.showStageColumn()).toBe(true);
    expect(view.residency.stageStack.keys()).toEqual(["stage:app:files"]);
  });

  it("holds the bound chat behind the launch until the workspace opens", () => {
    const view = mountResidency();
    cleanup = view.dispose;
    bindAndPrepare(view);
    expect(view.residency.chatStack.pending()).toBe(CHAT_KEY);
    expect(view.residency.chatStack.displayed()).toBe(LAUNCH_KEY);

    flush(() => view.setWorkspaceOpen(true));
    expect(view.residency.chatStack.displayed()).toBe(CHAT_KEY);
    expect(view.shell.state.launch?.launchId).toBe("l1");
  });

  it("drops the launch once its chat is shown in a revealed workspace", () => {
    const view = mountResidency();
    cleanup = view.dispose;
    bindAndPrepare(view);
    flush(() => view.setWorkspaceOpen(true));
    flush(() => view.setWorkspaceRevealed(true));
    expect(view.shell.state.launch).toBeNull();
    expect(view.residency.chatStack.keys()).toEqual([CHAT_KEY]);
    expect(view.residency.launchPresented()).toBe(false);
  });

  it("moves dropped focus to the composer as soon as the chat replaces the launch", () => {
    const view = mountResidency();
    cleanup = view.dispose;
    bindAndPrepare(view);
    flush(() => view.setWorkspaceOpen(true));
    expect(view.focusComposer).toHaveBeenCalledOnce();
    expect(view.shell.state.launch?.launchId).toBe("l1");
    flush(() => view.setWorkspaceRevealed(true));
    expect(view.focusComposer).toHaveBeenCalledOnce();
  });

  it("leaves focus the person moved outside the launch", () => {
    const view = mountResidency();
    cleanup = view.dispose;
    const elsewhere = document.createElement("button");
    document.body.append(elsewhere);
    elsewhere.focus();
    bindAndPrepare(view);
    flush(() => {
      view.setWorkspaceOpen(true);
      view.setWorkspaceRevealed(true);
    });
    expect(view.focusComposer).not.toHaveBeenCalled();
    expect(view.shell.state.launch).toBeNull();
  });

  it("moves focus held inside the leaving launch to the composer", () => {
    const view = mountResidency();
    cleanup = view.dispose;
    const surface = document.createElement("div");
    surface.dataset.residentKey = LAUNCH_KEY;
    const field = document.createElement("textarea");
    surface.append(field);
    document.body.append(surface);
    field.focus();
    bindAndPrepare(view);
    flush(() => {
      view.setWorkspaceOpen(true);
      view.setWorkspaceRevealed(true);
    });
    expect(view.focusComposer).toHaveBeenCalledOnce();
  });

  it("keeps a bound launch that navigation replaced from claiming the chat", () => {
    const view = mountResidency();
    cleanup = view.dispose;
    bindAndPrepare(view);
    flush(() => view.shell.commitStageScope({ projectId: "p1", sessionId: "s2" }));
    expect(view.shell.state.launch).toBeNull();
    expect(view.residency.chatStack.keys()).not.toContain(LAUNCH_KEY);
  });
});
