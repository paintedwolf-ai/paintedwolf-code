// @vitest-environment jsdom
import { createRoot } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createAppStore } from "../../store/app-state.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { mockProjectsStore } from "../../test/projects-fixture.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { createChatViewComposer } from "./chat-view-composer.tsx";
import type { ComposerSendResult } from "./Composer.tsx";
import type { ChatViewProps } from "./chat-view-props.ts";

afterEach(() => {
  setLycaonClientForTest(null);
});

describe("createChatViewComposer prompt send results", () => {
  it("treats an unconsumed prompt send as not sent on sendPromptWithStreamFollow", async () => {
    const client = stubClient({});
    setLycaonClientForTest(client);
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const results: ComposerSendResult[] = [
      { consumed: "none" },
      false,
      true,
    ];
    const onSend = vi.fn(async () => results.shift() as boolean | void);
    const props: ChatViewProps = {
      appStore,
      recents: createRecentsStore(),
      projects: mockProjectsStore([wireProject("/tmp/p", "proj-1")]),
      projectId: "proj-1",
      projectDir: "/tmp/p",
      sessionId: "sess-1",
      hasInitialPrompt: false,
      onOpenWorker: () => {},
      onOpenFiles: () => {},
      onSend,
      onStop: () => {},
    };

    const composer = createRoot((dispose) => {
      const instance = createChatViewComposer(props, {
        activity: {
          activeRun: () => undefined,
          catalogRun: () => undefined,
          chatLive: () => false,
          stopping: () => false,
          thinkingLabel: () => undefined,
          effectiveTurnClock: () => undefined,
          pauseHint: () => null,
          launcherTiles: () => [],
          showSessionLauncher: () => false,
          sessionHoldsExternalContent: () => false,
        } as unknown as Parameters<typeof createChatViewComposer>[1]["activity"],
        viewport: {
          jumpToTail: vi.fn(),
          resumeFollowing: vi.fn(),
        } as unknown as Parameters<typeof createChatViewComposer>[1]["viewport"],
        chrome: {
          tabRefocus: () => 0,
        } as unknown as Parameters<typeof createChatViewComposer>[1]["chrome"],
        workflow: {
          armed: () => null,
          busy: () => false,
          setArmed: vi.fn(),
          clearArmed: vi.fn(),
          armWorkflow: vi.fn(),
          toggleDrawerWithPicker: vi.fn(),
        } as unknown as Parameters<typeof createChatViewComposer>[1]["workflow"],
        blueprint: {
          composerPlaceholder: () => undefined,
        } as unknown as Parameters<typeof createChatViewComposer>[1]["blueprint"],
        queue: {
          arranging: () => false,
          beginArrange: vi.fn(),
          endArrange: vi.fn(),
          setPaused: vi.fn(),
          fireNow: vi.fn(),
          remove: vi.fn(),
          update: vi.fn(),
          reorder: vi.fn(),
          link: vi.fn(),
          unlink: vi.fn(),
          send: vi.fn(),
          cancelSend: vi.fn(),
        } as unknown as Parameters<typeof createChatViewComposer>[1]["queue"],
        surfaceActive: () => true,
        composerRefocus: () => 0,
        composerRehydrate: () => 0,
        clientOrThrow: () => client,
        connectedClient: () => client,
        chatNotices: () => ({ reportError: vi.fn() }) as unknown as ReturnType<Parameters<typeof createChatViewComposer>[1]["chatNotices"]>,
      });
      return { instance, dispose };
    });

    try {
      expect(await composer.instance.sendPromptWithStreamFollow({ text: "Retry prompt" })).toBe(false);
      expect(await composer.instance.sendPromptWithStreamFollow({ text: "Rejected prompt" })).toBe(false);
      expect(await composer.instance.sendPromptWithStreamFollow({ text: "Accepted prompt" })).toBe(true);
      expect(onSend).toHaveBeenCalledTimes(3);
    } finally {
      composer.dispose();
    }
  });
});
