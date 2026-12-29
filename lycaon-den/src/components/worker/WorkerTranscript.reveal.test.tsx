import { describe, expect, it, onTestFinished, vi } from "vitest";
import { render, waitFor } from "@solidjs/testing-library";
import { Show, flush } from "solid-js";
import type { WorkerTask } from "../../api/types.ts";
import { revealApprovalOrigin } from "../../chat/checkpoint/approval-reveal.ts";
import {
  createTranscriptViewportController,
  registerTranscriptViewport,
} from "../../chat/stream/transcript-viewport.tsx";
import { createAppStore } from "../../store/app-state.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { DEN_SCROLLPORT_VIEWPORT_CLASS } from "../../platform/scrolling/scrollport-frame-dom.ts";
import { REVEAL_FLASH_CLASS } from "../../ui/reveal-flash.ts";
import { createShellSessionDrawer } from "../shell/shell-session-drawer.ts";
import { installShellNavigationSinks } from "../shell/shell-navigation-sinks.ts";
import { WorkerTranscript } from "./WorkerTranscript.tsx";

vi.mock("../../platform/windows/item-windows.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../platform/windows/item-windows.ts")>()),
  startItemWindowViewMirror: vi.fn(async () => () => {}),
}));
vi.mock("../../platform/windows/workspace-view-registry.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../platform/windows/workspace-view-registry.ts")>()),
  startWorkspaceViewPresentationMirror: vi.fn(async () => () => {}),
}));

function makeWorker(id: string, childSessionId: string, parentSessionId: string): WorkerTask {
  return {
    id,
    label: id,
    agent_type: "implement",
    status: "running",
    brief: `Work for ${id}`,
    parent_session_id: parentSessionId,
    child_session_id: childSessionId,
    project_id: "proj-1",
    created_at: "2026-01-01T00:00:00Z",
  };
}

function seedWorkerToolRow(
  appStore: ReturnType<typeof createAppStore>,
  worker: WorkerTask,
  toolCallId: string,
  msgId: string,
) {
  appStore.actions.applyWorkerTranscriptRows(worker.child_session_id!, [
    {
      id: msgId,
      ord: 2,
      role: "tool",
      origin: "tool",
      authority: "none",
      trust_tier: "untrusted",
      worker_id: worker.id,
      content: `output for ${toolCallId}`,
      created_at: "2026-01-01T00:00:01Z",
      tool_result: {
        content: `output for ${toolCallId}`,
        tool: "command",
        tool_call_id: toolCallId,
        assistant_message_id: `${msgId}-assistant`,
      },
    },
  ]);
}

function mountMainChatViewport(sessionId: string) {
  const mainStream = document.createElement("div");
  mainStream.className = "den-chat-stream";
  mainStream.scrollTop = 180;
  document.body.appendChild(mainStream);

  const mainViewport = createTranscriptViewportController({ sessionId: () => sessionId });
  mainViewport.attachStream(mainStream);
  const releaseMain = registerTranscriptViewport(mainViewport);
  const mainRevealSpy = vi.spyOn(mainViewport, "revealAnchor");
  const mainEnsureSpy = vi.spyOn(mainViewport, "ensureVisible");

  onTestFinished(() => {
    releaseMain();
    mainViewport.attachStream(null);
    mainStream.remove();
  });

  return { mainStream, mainRevealSpy, mainEnsureSpy };
}

describe("WorkerTranscript reveal via shared drawer viewport", () => {
  it("mounts the worker drawer late for Show in chat, marks the worker step, and leaves main chat unmoved", async () => {
    const parentSessionId = "parent-sess-1";
    const worker1 = makeWorker("worker-1", "child-sess-1", parentSessionId);
    const worker2 = makeWorker("worker-2", "child-sess-2", parentSessionId);

    const shell = createShellStore("connected");
    shell.commitStageScope({ projectId: "proj-1", sessionId: parentSessionId });
    const appStore = createAppStore();
    appStore.actions.setWorkers([worker1, worker2]);
    seedWorkerToolRow(appStore, worker1, "worker-step-call", "worker-msg-1");

    const { mainStream, mainRevealSpy, mainEnsureSpy } = mountMainChatViewport(parentSessionId);

    let drawer!: ReturnType<typeof createShellSessionDrawer>;
    const view = render(() => {
      drawer = createShellSessionDrawer({
        appStore,
        recents: createRecentsStore(),
        activeChat: () => ({ projectId: "proj-1", sessionId: parentSessionId }),
        revealConversation: vi.fn(async () => true),
        resumeSession: vi.fn(async () => undefined),
        navigateFromSearch: vi.fn(async () => undefined),
        revealFromSearch: vi.fn(),
      });
      installShellNavigationSinks({
        shell,
        appStore,
        projects: { byId: () => undefined } as never,
        activeChat: () => ({ projectId: "proj-1", sessionId: parentSessionId }),
        showNoProviderBanner: () => false,
        openStageWithPlacement: vi.fn(),
        openSearch: vi.fn(),
        openNotificationSession: vi.fn(),
        revealConversation: vi.fn(async () => true),
        resumeSession: vi.fn(async () => undefined),
        revealWorkerAnchor: drawer.revealWorkerAnchor,
        closeSearch: vi.fn(),
        closeCrossbar: vi.fn(),
        setNav: vi.fn(),
        openSettings: vi.fn(),
        selectContextSection: vi.fn(),
      });
      return (
        <Show when={drawer.workersOpen()}>
          <div class={DEN_SCROLLPORT_VIEWPORT_CLASS}>
            <WorkerTranscript
              workerId={drawer.selectedWorkerId()}
              workers={[worker1, worker2]}
              appStore={appStore}
              projectDir="/tmp/p"
            />
          </div>
        </Show>
      );
    });
    onTestFinished(() => view.unmount());

    expect(drawer.workersOpen()).toBe(false);
    expect(document.querySelector(".den-worker-transcript-pane")).toBeNull();

    // Trigger "Show in chat" while the worker drawer is still unmounted.
    flush(() => {
      revealApprovalOrigin({ toolCallId: "worker-step-call", sessionId: "child-sess-1" });
    });

    expect(drawer.workersOpen()).toBe(true);
    expect(drawer.selectedWorkerId()).toBe("worker-1");

    await waitFor(() => {
      const step = document.querySelector<HTMLElement>(
        '.den-worker-transcript-pane [data-tool-call-id="worker-step-call"]',
      );
      expect(step).not.toBeNull();
      expect(step!.classList.contains(REVEAL_FLASH_CLASS)).toBe(true);
    });

    expect(mainRevealSpy).not.toHaveBeenCalled();
    expect(mainEnsureSpy).not.toHaveBeenCalled();
    expect(mainStream.scrollTop).toBe(180);
  });

  it("reveals and marks a worker step through revealInTranscript without moving main chat", async () => {
    const parentSessionId = "parent-sess-search";
    const worker1 = makeWorker("worker-s1", "child-sess-s1", parentSessionId);

    const appStore = createAppStore();
    appStore.actions.setWorkers([worker1]);
    seedWorkerToolRow(appStore, worker1, "worker-search-call", "worker-msg-s1");

    const { mainStream, mainRevealSpy, mainEnsureSpy } = mountMainChatViewport(parentSessionId);

    let drawer!: ReturnType<typeof createShellSessionDrawer>;
    const view = render(() => {
      drawer = createShellSessionDrawer({
        appStore,
        recents: createRecentsStore(),
        activeChat: () => ({ projectId: "proj-1", sessionId: parentSessionId }),
        revealConversation: vi.fn(async () => true),
        resumeSession: vi.fn(async () => undefined),
        navigateFromSearch: vi.fn(async () => undefined),
        revealFromSearch: vi.fn(),
      });
      return (
        <Show when={drawer.workersOpen()}>
          <div class={DEN_SCROLLPORT_VIEWPORT_CLASS}>
            <WorkerTranscript
              workerId={drawer.selectedWorkerId()}
              workers={[worker1]}
              appStore={appStore}
              projectDir="/tmp/p"
            />
          </div>
        </Show>
      );
    });
    onTestFinished(() => view.unmount());

    drawer.revealInTranscript("proj-1", {
      sessionId: parentSessionId,
      workerId: "worker-s1",
      anchor: { chicklet: "tool", anchorId: "worker-search-call" },
    });

    await waitFor(() => {
      const step = document.querySelector<HTMLElement>(
        '.den-worker-transcript-pane [data-tool-call-id="worker-search-call"]',
      );
      expect(step).not.toBeNull();
      expect(step!.classList.contains(REVEAL_FLASH_CLASS)).toBe(true);
    });

    expect(mainRevealSpy).not.toHaveBeenCalled();
    expect(mainEnsureSpy).not.toHaveBeenCalled();
    expect(mainStream.scrollTop).toBe(180);
  });

  it("does nothing when the user switches to another worker before the reveal completes", async () => {
    const parentSessionId = "parent-sess-switch";
    const worker1 = makeWorker("worker-a", "child-sess-a", parentSessionId);
    const worker2 = makeWorker("worker-b", "child-sess-b", parentSessionId);

    const appStore = createAppStore();
    appStore.actions.setWorkers([worker1, worker2]);
    seedWorkerToolRow(appStore, worker1, "worker-a-call", "worker-msg-a");
    seedWorkerToolRow(appStore, worker2, "worker-b-call", "worker-msg-b");

    let drawer!: ReturnType<typeof createShellSessionDrawer>;
    const view = render(() => {
      drawer = createShellSessionDrawer({
        appStore,
        recents: createRecentsStore(),
        activeChat: () => ({ projectId: "proj-1", sessionId: parentSessionId }),
        revealConversation: vi.fn(async () => true),
        resumeSession: vi.fn(async () => undefined),
        navigateFromSearch: vi.fn(async () => undefined),
        revealFromSearch: vi.fn(),
      });
      return (
        <Show when={drawer.workersOpen()}>
          <div class={DEN_SCROLLPORT_VIEWPORT_CLASS}>
            <WorkerTranscript
              workerId={drawer.selectedWorkerId()}
              workers={[worker1, worker2]}
              appStore={appStore}
              projectDir="/tmp/p"
            />
          </div>
        </Show>
      );
    });
    onTestFinished(() => view.unmount());

    // Start revealing worker-a, mounting the drawer late.
    let revealPromise!: Promise<boolean>;
    flush(() => {
      revealPromise = drawer.revealWorkerAnchor({
        parentSessionId,
        workerId: "worker-a",
        childSessionId: "child-sess-a",
        anchor: { chicklet: "tool", anchorId: "worker-a-call" },
      });
    });

    // Switch to worker-b while worker-a's reveal is still in flight.
    flush(() => {
      drawer.openWorkers("worker-b");
    });

    const revealed = await revealPromise;
    expect(revealed).toBe(false);
    expect(drawer.selectedWorkerId()).toBe("worker-b");
    expect(document.querySelector(`.${REVEAL_FLASH_CLASS}`)).toBeNull();
  });
});
