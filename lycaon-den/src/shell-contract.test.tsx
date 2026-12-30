// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { cleanup, render, screen } from "@solidjs/testing-library";
import { createSignal } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ChatWorkspace } from "./components/shell/ChatWorkspace.tsx";
import { ShellStageColumn } from "./components/shell/ShellColumns.tsx";
import { STAGE_RENDER_FAILED_CODE } from "./components/shell/StageErrorBoundary.tsx";
import { createAppStore } from "./store/app-state.ts";
import { createSettingsStore } from "./store/settings-store.ts";
import { createShellStore } from "./store/shell-store.ts";

const chatBoundaryState = vi.hoisted(() => ({ throwOnRender: false }));
vi.mock("./components/chatview/ChatView.tsx", () => ({
  ChatView: () => {
    if (chatBoundaryState.throwOnRender) {
      throw new Error("mounted chat stage exploded");
    }
    return <div data-testid="chat-stage-ok" />;
  },
}));
vi.mock("./components/nav/ChatTabRail.tsx", () => ({
  ChatTabRail: () => <div data-testid="chat-header-chrome" />,
}));
vi.mock("./components/nav/ChatTopChromeStack.tsx", () => ({
  ChatTopChromeStack: () => null,
}));
vi.mock("./settings/extensions/verify-test-suggestion.ts", () => ({
  createVerifyTestSuggestion: () => ({ suggesting: () => false }),
}));
vi.mock("./notices/notice-select.ts", () => ({
  hasSharedNotices: () => false,
  selectSessionNotices: () => [],
}));

const root = join(dirname(fileURLToPath(import.meta.url)), "..");

describe("shell contract", () => {
  afterEach(cleanup);

  it("package.json must not list external SDK transport dependencies", () => {
    const pkg = JSON.parse(
      readFileSync(join(root, "package.json"), "utf8"),
    ) as { dependencies?: Record<string, string> };
    for (const dep of Object.keys(pkg.dependencies ?? {})) {
      expect(dep).not.toMatch(/@.*\/sdk$/);
    }
  });

  // A failing stage must be contained when mounted rather than tearing down the shell column.
  it("contains a failing mounted stage inside ShellStageColumn without losing stage chrome", () => {
    const logged = vi.spyOn(console, "error").mockImplementation(() => {});
    const idle = () => undefined;
    try {
      const view = render(() => (
        <ShellStageColumn
          occupied={true}
          stageId="files"
          stack={{
            keys: () => ["stage:proj:files"],
            presence: () => "active",
            pending: () => null,
            displayed: () => "stage:proj:files",
            prepared: () => true,
            generation: () => 0,
            markReady: idle,
            withdraw: idle,
          }}
          back={null}
          edges={{
            nav: { collapsed: false, automatic: false, side: "left", onExpand: idle },
            conversation: {
              collapsed: false,
              side: "right",
              onExpand: idle,
              hiddenWhenNarrow: false,
              onWiden: idle,
              widenRefusals: () => 0,
            },
          }}
          windowEdges={[]}
          appStore={createAppStore()}
          sessionTabs={{ sessionId: () => null, openTab: () => null, selectTab: idle, showConversation: idle }}
          workers={{ selectedWorkerId: () => null, openWorkers: idle, worklogOpen: () => false, openWorklog: idle }}
          notifications={<div data-testid="shell-column-chrome" />}
          waitingVisible={false}
          preparation={undefined}
          onReady={idle}
        >
          {() => {
            throw new Error("mounted stage exploded");
          }}
        </ShellStageColumn>
      ));

      const stageMain = screen.getByRole("main", { name: "Stage" });
      const stop = stageMain.querySelector('[data-testid="critical-stop"]');
      expect(stop).not.toBeNull();
      expect(stop?.getAttribute("data-code")).toBe(STAGE_RENDER_FAILED_CODE);
      expect(stop?.textContent).toContain("mounted stage exploded");
      expect(view.getByTestId("shell-column-chrome")).toBeTruthy();
      expect(logged).toHaveBeenCalled();
    } finally {
      logged.mockRestore();
    }
  });

  // A failing chat render must be contained by ChatWorkspace's stage error boundary without losing chat header chrome.
  it("contains a failing mounted chat inside ChatWorkspace without losing header chrome", () => {
    const logged = vi.spyOn(console, "error").mockImplementation(() => {});
    chatBoundaryState.throwOnRender = true;
    try {
      const appStore = createAppStore();
      appStore.actions.setSidecarStatus("connected");
      const shell = createShellStore("connected");
      shell.commitStageScope({ projectId: "proj-1", sessionId: "sess-1" });
      const settingsStore = createSettingsStore();
      const idle = () => undefined;
      const idleAsync = async () => undefined;
      const [selectedWorkerId] = createSignal<string | null>(null);
      const [worklogOpen] = createSignal(false);

      const view = render(() => (
        <ChatWorkspace
          shell={shell}
          appStore={appStore}
          recents={{} as never}
          projects={{} as never}
          chat={{ projectId: "proj-1", sessionId: "sess-1" }}
          pending={() => false}
          surfaceActive={() => true}
          sessionPresented={() => true}
          settingsStore={settingsStore}
          costStore={{ state: { session: { estimated_nano_usd: 0 } } } as never}
          notices={{ index: () => new Map(), dismiss: idle, dismissScope: idle } as never}
          actions={{ sendPrompt: idleAsync, stopChat: idleAsync, resumeSpendLimitedChat: idleAsync } as never}
          sessionDrawer={{
            selectedWorkerId,
            worklogOpen,
            openWorklog: idle,
            openWorkers: idle,
          }}
          panes={{
            windowNavCollapsed: () => false,
            navTouchesChat: () => true,
            navAutomaticallyCollapsed: () => false,
            contextHidden: () => false,
            navSide: () => "left",
            showWindowNav: async () => true,
            conversationSeam: () => false,
            windowEdgeClaims: () => [],
          } as never}
          onboarding={{ showNoProviderBanner: () => false, providerGap: () => null as never }}
          projectDirForChat={() => "/workspace"}
          splitLive={() => false}
          notificationStack={() => null}
          showPromoteNudge={() => false}
          showNoFolderBanner={() => false}
          onPromote={idle}
          dismissDraftPromoteBanner={idle}
          dismissNoFolderBanner={idle}
          addFolderToActiveProject={idleAsync}
          onOpenBudgets={idle}
          onOpenProviders={idle}
          onOpenTests={idle}
          onOpenFiles={idle}
        />
      ));

      const chatMain = screen.getByRole("main", { name: "Chat" });
      const stop = chatMain.querySelector('[data-testid="critical-stop"]');
      expect(stop).not.toBeNull();
      expect(stop?.getAttribute("data-code")).toBe(STAGE_RENDER_FAILED_CODE);
      expect(stop?.textContent).toContain("mounted chat stage exploded");
      expect(view.getByTestId("chat-header-chrome")).toBeTruthy();
      expect(logged).toHaveBeenCalled();
    } finally {
      chatBoundaryState.throwOnRender = false;
      logged.mockRestore();
    }
  });
});
