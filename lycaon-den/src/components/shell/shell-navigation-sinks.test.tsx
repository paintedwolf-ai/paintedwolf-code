import { render } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import { installShellNavigationSinks } from "./shell-navigation-sinks.ts";
import { revealApprovalOrigin } from "../../chat/checkpoint/approval-reveal.ts";
import { openSourceLocation } from "../../platform/navigation/open-source.ts";
import { openFilesSurface } from "../../platform/navigation/open-files-surface.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { resolveGitWorktreeTarget } from "../../store/git-cache-actions.ts";
import { loadWorktreeInventory } from "../git/worktree-inventory.ts";
import { worktreeEntry } from "../../test/worktree-catalog.ts";
import { flush } from "solid-js";
import type { registerComposerAttachmentSink } from "../../chat/composer/add-to-chat.ts";
import type { setStatusChipNavigationSink } from "../../chat/status/status-navigation-sink.ts";
import type { setShellNoticeActionSinks } from "../../notices/notice-actions.ts";
const seams = vi.hoisted(() => ({
  attachment: null as unknown as Parameters<typeof registerComposerAttachmentSink>[0],
  status: null as Parameters<typeof setStatusChipNavigationSink>[0], notice: null as Parameters<typeof setShellNoticeActionSinks>[0],
  detach: vi.fn(), itemMirror: vi.fn(), workspaceMirror: vi.fn(),
  revealChicklet: vi.fn((_getContainer: () => HTMLElement | null, _target: unknown) => Promise.resolve("revealed" as const)),
}));
vi.mock("../../chat/transcript/presentation/transcript-reveal.ts", () => ({
  revealChicklet: (getContainer: () => HTMLElement | null, target: unknown) => seams.revealChicklet(getContainer, target),
}));
vi.mock("../../chat/composer/add-to-chat.ts", () => ({ registerComposerAttachmentSink: (p: typeof seams.attachment) => { seams.attachment = p; return seams.detach; } }));
vi.mock("../../chat/status/status-navigation-sink.ts", async (original) => {
  const actual = await original<typeof import("../../chat/status/status-navigation-sink.ts")>();
  return {
    ...actual,
    setStatusChipNavigationSink: (p: typeof seams.status) => {
      actual.setStatusChipNavigationSink(p);
      seams.status = p;
    },
  };
});
vi.mock("../../notices/notice-actions.ts", async (original) => {
  const actual = await original<typeof import("../../notices/notice-actions.ts")>();
  return {
    ...actual,
    setShellNoticeActionSinks: (p: typeof seams.notice) => {
      actual.setShellNoticeActionSinks(p);
      seams.notice = p;
    },
  };
});
vi.mock("../../platform/windows/item-windows.ts", async (original) => ({ ...(await original<typeof import("../../platform/windows/item-windows.ts")>()), startItemWindowViewMirror: seams.itemMirror }));
vi.mock("../../platform/windows/workspace-view-registry.ts", async (original) => ({ ...(await original<typeof import("../../platform/windows/workspace-view-registry.ts")>()), startWorkspaceViewPresentationMirror: seams.workspaceMirror }));

describe("shell navigation sink lifetime", () => {
  it("routes status and attachment actions and disposes mirrors that resolve after unmount", async () => {
    let finishItems!: (stop: () => void) => void; let finishWorkspace!: (stop: () => void) => void;
    seams.itemMirror.mockReturnValue(new Promise<void>((resolve) => { finishItems = resolve as never; }));
    seams.workspaceMirror.mockReturnValue(new Promise<void>((resolve) => { finishWorkspace = resolve as never; }));
    const shell = createShellStore("connected"); shell.commitStageScope({ projectId: "project", sessionId: "session" });
    const appStore = createAppStore(); appStore.actions.setSidecarStatus("connected");
    const calls = { openStageWithPlacement: vi.fn(), openSearch: vi.fn(), openNotificationSession: vi.fn(), revealConversation: vi.fn(async () => true),
      resumeSession: vi.fn(async () => undefined), openWorkers: vi.fn(), closeSearch: vi.fn(), closeCrossbar: vi.fn(), setNav: vi.fn(),
      openSettings: vi.fn(), selectContextSection: vi.fn() };
    const view = render(() => {
      installShellNavigationSinks({ shell, appStore, projects: { byId: () => ({ roots: [{ id: "root" }] }) } as never,
        activeChat: () => ({ projectId: "project", sessionId: "session" }), showNoProviderBanner: () => false, ...calls });
      return null;
    });
    seams.notice?.openAIProviders?.(); expect(calls.openSettings).toHaveBeenCalledWith("providers");
    seams.status?.({ kind: "project-context", stage: "security" });
    seams.status?.({ kind: "project-configuration", section: "trust" });
    seams.status?.({ kind: "settings", section: "providers" });
    expect(calls.openStageWithPlacement).toHaveBeenCalledWith("security", "routed"); expect(calls.selectContextSection).toHaveBeenCalledWith("trust");
    expect(seams.attachment.sessionId()).toBe("session"); expect(seams.attachment.projectId()).toBe("project");
    expect(seams.attachment.projectRoots()).toEqual([{ id: "root" }]); expect(seams.attachment.blockReason()).toBeNull();
    seams.attachment.reveal(); expect(calls.setNav).toHaveBeenCalledWith("projects"); expect(calls.closeSearch).toHaveBeenCalledOnce();
    const lookup = () => ({ roots: [{ id: "root", path: "/repo", label: "repo", is_primary: true }] });
    await loadWorktreeInventory({ listGitWorktrees: async () => ({
      repo_id: "repo-1",
      project_checkout_id: "wt-0",
      worktrees: [worktreeEntry("wt-0", { is_project_checkout: true }), worktreeEntry("wt-1")],
    }) }, "other-project", "", "repo-1");
    await openSourceLocation({
      projectId: "other-project",
      address: { kind: "exact", rootId: "root", path: "src/a.ts" },
      repoId: "repo-1",
      worktreeId: "wt-1",
      selectCheckout: true,
      entryKind: "file",
      intent: "permanent",
    }, { lookup });
    flush();
    expect(resolveGitWorktreeTarget(appStore.state, "other-project", "repo-1")).toBe("wt-1");
    await openSourceLocation({
      projectId: "project",
      address: { kind: "exact", rootId: "root", path: "src" },
      worktreeId: "wt-1",
      entryKind: "folder",
      action: "reveal",
      intent: "permanent",
    }, { lookup });
    openFilesSurface({ kind: "stage", projectId: "project" });
    expect(calls.openStageWithPlacement).toHaveBeenCalledWith("files", "routed");
    view.unmount(); expect(seams.status).toBeNull(); expect(seams.notice).toBeNull(); expect(seams.detach).toHaveBeenCalledOnce();
    const stopItems = vi.fn(); const stopWorkspace = vi.fn(); finishItems(stopItems); finishWorkspace(stopWorkspace);
    await Promise.resolve();
    expect(stopItems).toHaveBeenCalledOnce(); expect(stopWorkspace).toHaveBeenCalledOnce();
  });

  it("reveals approval origins in the matching chat or worker transcript pane", () => {
    seams.revealChicklet.mockClear();
    seams.itemMirror.mockResolvedValue(() => {});
    seams.workspaceMirror.mockResolvedValue(() => {});
    const shell = createShellStore("connected");
    shell.commitStageScope({ projectId: "project", sessionId: "session" });
    const appStore = createAppStore();
    appStore.actions.setWorkers([{
      id: "worker-1",
      parent_session_id: "session",
      child_session_id: "worker-session",
      agent_type: "implementer",
      label: "Worker",
      status: "running",
      created_at: "2026-12-26T00:00:00Z",
    }]);
    const openWorkers = vi.fn();
    const revealConversation = vi.fn(async () => true);
    const chatStream = document.createElement("div");
    chatStream.className = "den-chat-stream";
    document.body.appendChild(chatStream);
    const view = render(() => {
      installShellNavigationSinks({
        shell, appStore, projects: { byId: () => undefined } as never,
        activeChat: () => ({ projectId: "project", sessionId: "session" }),
        showNoProviderBanner: () => false,
        openStageWithPlacement: vi.fn(), openSearch: vi.fn(), openNotificationSession: vi.fn(),
        revealConversation, resumeSession: vi.fn(async () => undefined), openWorkers,
        closeSearch: vi.fn(), closeCrossbar: vi.fn(), setNav: vi.fn(),
        openSettings: vi.fn(), selectContextSection: vi.fn(),
      });
      return null;
    });
    try {
      // Worker command before the worker pane mounts: waits for .den-worker-transcript-pane, not .den-chat-stream.
      revealApprovalOrigin({ toolCallId: "call-worker", sessionId: "worker-session" });
      expect(openWorkers).toHaveBeenCalledWith("worker-1");
      expect(revealConversation).not.toHaveBeenCalled();
      const workerGetContainer = seams.revealChicklet.mock.calls[0]![0];
      expect(workerGetContainer()).toBeNull();

      const workerPane = document.createElement("div");
      workerPane.className = "den-worker-transcript-pane";
      document.body.appendChild(workerPane);
      try {
        expect(workerGetContainer()).toBe(workerPane);

        // Main-chat command while the worker pane is open: targets .den-chat-stream, not .den-worker-transcript-pane.
        revealApprovalOrigin({ toolCallId: "call-main", sessionId: "session" });
        expect(revealConversation).toHaveBeenCalledOnce();
        const mainGetContainer = seams.revealChicklet.mock.calls[1]![0];
        expect(mainGetContainer()).toBe(chatStream);
      } finally {
        workerPane.remove();
      }
    } finally {
      view.unmount();
      chatStream.remove();
    }
  });
});

it("admits the latest Activity link before publishing focus or changing the shell project", async () => {
  const { ownActivityDraft } = await import("../../platform/navigation/activity-navigation.ts");
  const { openRunningStage, activityFocusRequest, resetOpenRunningForTests } =
    await import("../../platform/navigation/open-running.ts");
  const { setConfirmDestructivePresenter } = await import("../../platform/interaction/confirm-dialog.ts");
  resetOpenRunningForTests();
  const shell = createShellStore("connected");
  shell.commitStageScope({ projectId: "project", sessionId: "session" });
  seams.itemMirror.mockResolvedValue(() => {});
  seams.workspaceMirror.mockResolvedValue(() => {});
  const switchProject = vi.fn();
  const view = render(() => {
    installShellNavigationSinks({
      shell, appStore: createAppStore(), projects: { byId: vi.fn() } as never, activeChat: () => null,
      openStageWithPlacement: vi.fn(), openSearch: vi.fn(), openNotificationSession: vi.fn(),
      revealConversation: vi.fn(async () => true), resumeSession: vi.fn(async () => undefined),
      openWorkers: vi.fn(), closeSearch: vi.fn(), closeCrossbar: vi.fn(), setNav: vi.fn(), openSettings: vi.fn(),
      selectContextSection: vi.fn(), showNoProviderBanner: () => false, openRunningForProject: switchProject,
    });
    return null;
  });
  const discard = vi.fn();
  const draft = ownActivityDraft("project", () => true, discard);
  let decide!: (approved: boolean) => void;
  const ask = vi.fn(() => new Promise<boolean>(resolve => { decide = resolve; }));
  const stop = setConfirmDestructivePresenter(ask);
  try {
    openRunningStage({ projectId: "other", watchId: "one" });
    expect(switchProject).not.toHaveBeenCalled();
    expect(activityFocusRequest()).toBeNull();
    decide(false);
    await new Promise<void>(resolve => setImmediate(resolve));
    expect(discard).not.toHaveBeenCalled();
    expect(switchProject).not.toHaveBeenCalled();

    draft.submitting();
    openRunningStage({ projectId: "earlier", createNew: true });
    openRunningStage({ projectId: "later", watchId: "two" });
    expect(ask).toHaveBeenCalledTimes(1);
    draft.failed();
    openRunningStage({ projectId: "final", sessionId: "target" });
    expect(ask).toHaveBeenCalledTimes(2);
    expect(activityFocusRequest()).toBeNull();
    decide(true);
    await new Promise<void>(resolve => setImmediate(resolve));
    expect(switchProject).toHaveBeenCalledExactlyOnceWith("final");
    flush();
    expect(discard).toHaveBeenCalledOnce();
    expect(activityFocusRequest()).toMatchObject({ projectId: "final", sessionId: "target", serial: 1 });
  } finally {
    stop();
    draft.retire();
    view.unmount();
    resetOpenRunningForTests();
  }
});
