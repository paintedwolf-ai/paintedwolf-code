// @vitest-environment jsdom
import { createRoot } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { EMPTY_APP_STATE_V1 } from "../../../shared/app-state-types.ts";
import { resetLayoutForTests } from "../../layout/layout-test-support.ts";
import { resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { saveStagePlacementMode, stagePlacementMode } from "../../shell/workspace-layout.ts";
import { createShellStagePlacement } from "./shell-stage-placement.ts";

vi.mock("../../platform/windows/window-chrome.ts", () => ({ widenWindowBy: async () => undefined }));

beforeEach(() => {
  resetAppStateSnapshotForTests({ ...EMPTY_APP_STATE_V1 });
  resetLayoutForTests();
});
afterEach(() => resetLayoutForTests());

function mountPlacement() {
  const shell = createShellStore("connected");
  const startNewChat = vi.fn(async () => true);
  let placement!: ReturnType<typeof createShellStagePlacement>;
  const dispose = createRoot((d) => {
    placement = createShellStagePlacement({
      shell, isPeerWindow: true, activeProjectId: () => shell.state.activeProjectId,
      readyChat: () => null, nav: () => "projects", stageAvailable: () => true,
      windowNavUserCollapsed: (() => false) as never,
      navigationIntent: { begin: () => ({ current: () => true }) } as never,
      ensureSearch: vi.fn(), startNewChat: startNewChat as never,
      sidebarSections: (() => ({ pinned: [], chats: [] })) as never,
      resumeConversation: vi.fn(async () => undefined), openStage: vi.fn(),
      suppressShellForFirstRun: () => false, chatReady: () => false,
    });
    return d;
  });
  return { shell, placement, startNewChat, dispose };
}

describe("stage placement", () => {
  it("changes a foreground launch's layout without starting a chat", async () => {
    await saveStagePlacementMode({ mode: "split", companion: "files" });
    const view = mountPlacement();
    view.shell.openLaunch("launch-1");
    await view.placement.applyStagePlacement("files", "inline");
    expect(stagePlacementMode()).toBe("inline");
    await view.placement.applyStagePlacement("files", "split");
    expect(stagePlacementMode()).toBe("split");
    expect(view.startNewChat).not.toHaveBeenCalled();
    view.dispose();
  });

  it("leaves Home's layout alone", async () => {
    await saveStagePlacementMode({ mode: "split", companion: "files" });
    const view = mountPlacement();
    await view.placement.applyStagePlacement("files", "inline");
    expect(stagePlacementMode()).toBe("split");
    view.dispose();
  });
});
