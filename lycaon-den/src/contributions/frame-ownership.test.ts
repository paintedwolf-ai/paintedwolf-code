// @vitest-environment jsdom
import { render } from "@solidjs/testing-library";
import { createSignal } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { STOCK_FRAME } from "./stock-frame.generated.ts";
import {
  CONTRIBUTION_FRAME_STORAGE_KEY,
  clearContributionFrameCache,
  readContributionFrameCache,
  writeContributionFrameCache,
} from "./contribution-frame-cache.ts";
import { frameKeymapSource } from "./frame-keymap.ts";
import { evaluateCondition } from "./conditions.ts";
import { liveShellFactLookup, setShellFactState } from "./shell-facts.ts";
import { dispatchContributionCommand } from "./dispatch.ts";
import {
  resetContributionStoreForTest,
  seedContributionFrameForTest,
} from "./contribution-store.ts";
import { createShellContributions } from "../components/shell/shell-contributions.ts";
import { createShellStore } from "../store/shell-store.ts";
import { createAppStore } from "../store/app-state.ts";
import { stubClient } from "../test/client-fixture.ts";
import type { ContributionFrameResponse } from "../api/types.ts";

const prefillSpy = vi.hoisted(() => vi.fn(async () => undefined));
vi.mock("../chat/composer/add-to-chat.ts", () => ({ runComposerPrefillEffect: prefillSpy }));
vi.mock("../platform/connection/app-connection.ts", () => ({ getLycaonClient: () => null }));

describe("contribution frame ownership, cache shape, and fact guards", () => {
  beforeEach(() => {
    localStorage.clear();
    clearContributionFrameCache();
    resetContributionStoreForTest();
  });

  afterEach(() => {
    resetContributionStoreForTest();
    clearContributionFrameCache();
  });

  it("enforces project ownership through the real shell-contributions effect sink across switches, clears, and null-origin requests", async () => {
    prefillSpy.mockClear();
    const projectCmdId = "ext:prefill-project-cmd";
    const sessionCmdId = "ext:prefill-session-cmd";
    const frame: ContributionFrameResponse = {
      ...STOCK_FRAME,
      frame_revision: "rev-prefill",
      commands: [
        {
          id: projectCmdId,
          title: "Prefill from project",
          extension_id: "ext",
          invocation: "project",
          action_kind: "composer_prefill",
        } as never,
        {
          id: sessionCmdId,
          title: "Prefill from session",
          extension_id: "ext",
          invocation: "session",
          action_kind: "composer_prefill",
        } as never,
      ],
    };
    seedContributionFrameForTest(frame);

    const shell = createShellStore("connected");
    shell.commitStageScope({ projectId: "proj-A", sessionId: "sess-A" });
    const appStore = createAppStore();
    const [nav] = createSignal<"projects" | "chats" | "files" | "settings">("chats");
    const view = render(() => {
      createShellContributions({
        shell,
        appStore,
        activeChat: () =>
          shell.state.activeProjectId && shell.state.activeSessionId
            ? { projectId: shell.state.activeProjectId, sessionId: shell.state.activeSessionId }
            : null,
        readyChat: () => null,
        nav,
        windowNavCollapsed: () => false,
        contextHidden: () => false,
        splitLive: () => false,
        stageColumnStageId: () => null,
        stageFeatureFlags: () => ({ securityScannersEnabled: false }),
        focusedPeerSubject: () => null,
        focusedPeerViews: () => [],
        openStageWithPlacement: vi.fn(),
        openCommand: vi.fn(),
        windowFocused: () => true,
      });
      return null;
    });

    try {
      let resolveDelayed: ((v: unknown) => void) | undefined;
      const client = stubClient({
        invokeProjectCommand: vi.fn(
          () => new Promise((resolve) => { resolveDelayed = resolve; }) as never,
        ),
        invokeSessionCommand: vi.fn(
          () => new Promise((resolve) => { resolveDelayed = resolve; }) as never,
        ),
      });

      // 1. A -> B: delayed response after project switch is dropped.
      const switchedPending = dispatchContributionCommand(projectCmdId, {
        client,
        projectId: "proj-A",
        sessionId: "sess-A",
      });
      await vi.waitFor(() => expect(resolveDelayed).toBeDefined());
      shell.commitStageScope({ projectId: "proj-B", sessionId: "sess-B" });
      resolveDelayed!({
        frame_revision: "rev-prefill",
        status: "ok",
        ui_effect: { kind: "composer_prefill", text: "from A while on B" },
      });
      expect((await switchedPending).ok).toBe(true);
      expect(prefillSpy).not.toHaveBeenCalled();

      // 2. A -> no active project: delayed response after project closes is dropped.
      resolveDelayed = undefined;
      shell.commitStageScope({ projectId: "proj-A", sessionId: "sess-A" });
      const closedPending = dispatchContributionCommand(projectCmdId, {
        client,
        projectId: "proj-A",
        sessionId: "sess-A",
      });
      await vi.waitFor(() => expect(resolveDelayed).toBeDefined());
      shell.commitStageScope({ projectId: null, sessionId: null });
      resolveDelayed!({
        frame_revision: "rev-prefill",
        status: "ok",
        ui_effect: { kind: "composer_prefill", text: "from A while closed" },
      });
      expect((await closedPending).ok).toBe(true);
      expect(prefillSpy).not.toHaveBeenCalled();

      // 3. No initiating project (null) before B becomes active does not leak to B.
      resolveDelayed = undefined;
      const nullOriginPending = dispatchContributionCommand(sessionCmdId, {
        client,
        projectId: null,
        sessionId: "sess-0",
      });
      await vi.waitFor(() => expect(resolveDelayed).toBeDefined());
      shell.commitStageScope({ projectId: "proj-B", sessionId: "sess-B" });
      resolveDelayed!({
        frame_revision: "rev-prefill",
        status: "ok",
        ui_effect: { kind: "composer_prefill", text: "from null origin" },
      });
      expect((await nullOriginPending).ok).toBe(true);
      expect(prefillSpy).not.toHaveBeenCalled();

      // 4. Control: matching active project A receives its own prefill.
      resolveDelayed = undefined;
      shell.commitStageScope({ projectId: "proj-A", sessionId: "sess-A" });
      const matchingPending = dispatchContributionCommand(projectCmdId, {
        client,
        projectId: "proj-A",
        sessionId: "sess-A",
      });
      await vi.waitFor(() => expect(resolveDelayed).toBeDefined());
      resolveDelayed!({
        frame_revision: "rev-prefill",
        status: "ok",
        ui_effect: { kind: "composer_prefill", text: "from A matching" },
      });
      expect((await matchingPending).ok).toBe(true);
      expect(prefillSpy).toHaveBeenCalledTimes(1);
      expect(prefillSpy).toHaveBeenCalledWith("proj-A", "from A matching");
    } finally {
      view.unmount();
    }
  });

  it("rejects malformed cached keybinding and binding_defaults rows and recovers on valid cache", () => {
    for (const bad of [
      { ...STOCK_FRAME, keybindings: [null] },
      { ...STOCK_FRAME, keybindings: [{ id: "k1", command: "c1", scope: "global", bindings: null }] },
      { ...STOCK_FRAME, binding_defaults: [null] },
      { ...STOCK_FRAME, binding_defaults: [{ platform: "macos", chord: 123 }] },
    ]) {
      localStorage.setItem(
        CONTRIBUTION_FRAME_STORAGE_KEY,
        JSON.stringify({ version: 1, frame: bad }),
      );
      expect(readContributionFrameCache()).toBeNull();
      expect(localStorage.getItem(CONTRIBUTION_FRAME_STORAGE_KEY)).toBeNull();
    }

    // Valid frame caches and builds keymap cleanly.
    writeContributionFrameCache(STOCK_FRAME);
    const cached = readContributionFrameCache();
    expect(cached).not.toBeNull();
    expect(() => frameKeymapSource(cached!, "macos")).not.toThrow();
  });

  it("rejects inherited prototype fact names while resolving own declared facts", () => {
    setShellFactState({
      projectOpen: true,
      sessionExists: false,
      sessionIdle: false,
      activityLive: false,
      editor: null,
      requirementReady: () => false,
      configurationOn: () => false,
      focusedPanel: "chat",
      sidecarConnected: true,
      splitLive: false,
      filesStageActive: false,
      outsideFilePickerAvailable: false,
      filesTreeCollapsed: false,
      fileSummariesOn: false,
      fileSummariesKnown: false,
      filesVersionHistorical: false,
      peerOpenAvailable: false,
      peerViewsPresent: false,
      shellCommandPackaged: false,
      lineLayout: "default",
    } as never);
    const lookup = liveShellFactLookup()!;

    expect(evaluateCondition({ fact: "toString" as never, is: "" }, lookup)).toBe(false);
    expect(evaluateCondition({ fact: "constructor" as never, is: "" }, lookup)).toBe(false);
    expect(evaluateCondition({ fact: "made_up_fact" as never, is: "" }, lookup)).toBe(false);
    expect(evaluateCondition({ fact: "project_open" as never, is: "" }, lookup)).toBe(true);
    expect(lookup("toString" as never, "")).toBe(false);
  });
});
