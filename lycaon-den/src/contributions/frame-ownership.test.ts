// @vitest-environment jsdom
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
import { dispatchContributionCommand, registerUIEffectSink } from "./dispatch.ts";
import {
  resetContributionStoreForTest,
  seedContributionFrameForTest,
} from "./contribution-store.ts";
import { stubClient } from "../test/client-fixture.ts";
import type { ContributionFrameResponse } from "../api/types.ts";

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

  it("carries the initiating project to composerPrefill so switched-project responses can be rejected while stable project succeeds", async () => {
    const cmdId = "ext:prefill-cmd";
    const frame: ContributionFrameResponse = {
      ...STOCK_FRAME,
      frame_revision: "rev-prefill",
      commands: [
        {
          id: cmdId,
          title: "Prefill from project",
          extension_id: "ext",
          invocation: "project",
          action_kind: "composer_prefill",
        } as never,
      ],
    };
    seedContributionFrameForTest(frame);

    let activeProjectId = "proj-A";
    const accepted: Array<{ projectId: string; text: string }> = [];
    const unregister = registerUIEffectSink({
      navigate: vi.fn(),
      composerPrefill: (text, initiatingProjectId) => {
        if (initiatingProjectId && activeProjectId && initiatingProjectId !== activeProjectId) {
          return;
        }
        accepted.push({ projectId: initiatingProjectId ?? activeProjectId, text });
      },
    });

    // Delayed response after project switch A -> B is dropped.
    let resolveDelayed: ((v: unknown) => void) | undefined;
    const client = stubClient({
      invokeProjectCommand: vi.fn(
        () => new Promise((resolve) => { resolveDelayed = resolve; }) as never,
      ),
    });

    const switchedPending = dispatchContributionCommand(cmdId, {
      client,
      projectId: "proj-A",
      sessionId: "sess-A",
    });
    await vi.waitFor(() => expect(resolveDelayed).toBeDefined());
    activeProjectId = "proj-B";
    resolveDelayed!({
      frame_revision: "rev-prefill",
      status: "ok",
      ui_effect: { kind: "composer_prefill", text: "from A" },
    });
    expect((await switchedPending).ok).toBe(true);
    expect(accepted).toEqual([]);

    // Control: stable project B receives its own prefill.
    resolveDelayed = undefined;
    const stablePending = dispatchContributionCommand(cmdId, {
      client,
      projectId: "proj-B",
      sessionId: "sess-B",
    });
    await vi.waitFor(() => expect(resolveDelayed).toBeDefined());
    resolveDelayed!({
      frame_revision: "rev-prefill",
      status: "ok",
      ui_effect: { kind: "composer_prefill", text: "from B" },
    });
    expect((await stablePending).ok).toBe(true);
    expect(accepted).toEqual([{ projectId: "proj-B", text: "from B" }]);

    unregister();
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
