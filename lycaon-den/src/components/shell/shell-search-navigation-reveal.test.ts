// @vitest-environment jsdom
import { createRoot } from "solid-js";
import { afterEach, describe, expect, it, onTestFinished, vi } from "vitest";
import {
  createTranscriptViewportController,
  registerTranscriptViewport,
} from "../../chat/stream/transcript-viewport.tsx";
import { transcriptDisclosureKey } from "../../chat/transcript/presentation/transcript-disclosure-key.ts";
import {
  pinnedRevealTool,
} from "../../chat/transcript/presentation/transcript-reveal.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { createShellSearchNavigation } from "./shell-search-navigation.ts";

const reportError = vi.fn();
vi.mock("../../platform/connection/app-connection.ts", () => ({
  noticeReporterFor: () => ({ reportError }),
}));

afterEach(() => {
  reportError.mockClear();
  document.body.replaceChildren();
  vi.restoreAllMocks();
});

async function flushMicrotasks(turns = 6): Promise<void> {
  for (let i = 0; i < turns; i += 1) {
    await Promise.resolve();
  }
}

function createSearchNavigationFixture(sessionId: string) {
  const stream = document.createElement("div");
  stream.className = "den-chat-stream";
  stream.dataset.sessionId = sessionId;
  const body = document.createElement("div");
  body.className = "den-chat-stream-body";
  stream.append(body);
  document.body.append(stream);

  const controller = createTranscriptViewportController({
    sessionId: () => sessionId,
  });
  controller.attachStream(stream);
  const releaseController = registerTranscriptViewport(controller);
  vi.spyOn(controller, "ensureVisible").mockImplementation(() => {});

  const shell = createShellStore("connected");
  const navigation = createRoot((dispose) => {
    onTestFinished(dispose);
    return createShellSearchNavigation({
      shell,
      recents: { state: { recents: [] } } as never,
      closeSearch: vi.fn(),
      closeLauncher: vi.fn(),
      showProjects: vi.fn(),
      openProject: vi.fn(),
      resumeSession: vi.fn(async () => true),
      openWorkers: vi.fn(),
      openWorklog: vi.fn(),
      projects: { state: { projects: [] } } as never,
      activeProject: () => undefined,
      activeChat: () => ({ projectId: "p1", sessionId }) as never,
      setNav: vi.fn(),
      attentionIndex: () => new Map(),
      securityScannersFeatureOn: () => true,
      routeToStage: vi.fn(),
      selectSettingsSection: vi.fn(),
      openSettings: vi.fn(),
      openStageWithPlacement: vi.fn(),
      openConfiguration: vi.fn(),
      goHome: vi.fn(),
    });
  });

  return {
    stream,
    body,
    controller,
    navigation,
    releaseController,
  };
}

describe("shell search navigation reveal integration", () => {
  it("does not emit transcript_row_gone when jump B replaces jump A before mount", async () => {
    const sessionId = "s-replace-before-mount";
    const cardA = transcriptDisclosureKey.checkpoint("card-before-a");
    const cardB = transcriptDisclosureKey.checkpoint("card-before-b");
    const fixture = createSearchNavigationFixture(sessionId);

    const rowB = document.createElement("div");
    rowB.dataset.msgId = "m2";
    rowB.dataset.disclosureKey = cardB;
    rowB.className = "transcript-viewport-row";
    rowB.textContent = "second";
    fixture.body.append(rowB);

    const releaseView = fixture.controller.attachVirtualWindow({
      items: () => [
        { kind: "user", key: "m1", text: "first" },
        { kind: "user", key: "m2", text: "second" },
      ],
      readingPosition: () => null,
      offsetForPosition: () => null,
      scrollToIndex: vi.fn(),
      scrollToOffset: vi.fn(),
      ensureAnchorLoaded: async () => {},
      ensureRowLoaded: async () => {},
      readingDay: () => null,
      measureOrigin: () => {},
    });

    try {
      // Jump A starts while m1 is not mounted yet and waits in waitForRevealElement.
      fixture.navigation.revealFromSearch(
        { chicklet: "message", anchorId: "m1" },
        "p1",
        sessionId,
      );
      await flushMicrotasks();

      // Jump B replaces jump A on the same active session while m2 is already mounted.
      fixture.navigation.revealFromSearch(
        { chicklet: "message", anchorId: "m2" },
        "p1",
        sessionId,
      );
      await vi.waitFor(() => {
        expect(document.activeElement).toBe(rowB);
      });

      // Now m1 finally mounts; superseded jump A must settle without emitting transcript_row_gone.
      const rowA = document.createElement("div");
      rowA.dataset.msgId = "m1";
      rowA.dataset.disclosureKey = cardA;
      rowA.className = "transcript-viewport-row";
      rowA.textContent = "first";
      fixture.body.prepend(rowA);

      await flushMicrotasks(10);
      expect(reportError).not.toHaveBeenCalled();
      expect(document.activeElement).toBe(rowB);
      expect(fixture.controller.disclosures.isOpen(cardB)).toBe(true);
      expect(fixture.controller.disclosures.isOpen(cardA)).toBe(false);
    } finally {
      releaseView();
      fixture.releaseController();
    }
  });

  it("does not emit transcript_row_gone or steal focus when jump B replaces jump A during paint", async () => {
    const sessionId = "s-replace-during-paint";
    const cardA = transcriptDisclosureKey.checkpoint("card-paint-a");
    const cardB = transcriptDisclosureKey.checkpoint("card-paint-b");
    const fixture = createSearchNavigationFixture(sessionId);

    const rowA = document.createElement("div");
    rowA.dataset.msgId = "m1";
    rowA.dataset.disclosureKey = cardA;
    rowA.className = "transcript-viewport-row";
    rowA.textContent = "first";

    const rowB = document.createElement("div");
    rowB.dataset.msgId = "m2";
    rowB.dataset.disclosureKey = cardB;
    rowB.className = "transcript-viewport-row";
    rowB.textContent = "second";
    fixture.body.append(rowA, rowB);

    let rafQueue: FrameRequestCallback[] = [];
    vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
      rafQueue.push(cb);
      return rafQueue.length;
    });
    const flushFrame = async () => {
      const pending = rafQueue;
      rafQueue = [];
      for (const cb of pending) cb(performance.now());
      await flushMicrotasks();
    };

    let finishLoadB!: () => void;
    const loadB = new Promise<void>((resolve) => {
      finishLoadB = resolve;
    });

    const releaseView = fixture.controller.attachVirtualWindow({
      items: () => [
        { kind: "user", key: "m1", text: "first" },
        { kind: "user", key: "m2", text: "second" },
      ],
      readingPosition: () => null,
      offsetForPosition: () => null,
      scrollToIndex: vi.fn(),
      scrollToOffset: vi.fn(),
      ensureAnchorLoaded: async (anchor) => {
        if (anchor.anchorId === "m2") await loadB;
      },
      ensureRowLoaded: async () => {},
      readingDay: () => null,
      measureOrigin: () => {},
    });

    try {
      // Jump A applies disclosures and pauses inside nextPaint().
      fixture.navigation.revealFromSearch(
        { chicklet: "message", anchorId: "m1" },
        "p1",
        sessionId,
      );
      await flushMicrotasks();
      expect(fixture.controller.disclosures.isOpen(cardA)).toBe(true);
      expect(rafQueue.length).toBeGreaterThan(0);

      // Jump B starts while A is mid-paint, and pauses in ensureAnchorLoaded before claiming disclosures.
      fixture.navigation.revealFromSearch(
        { chicklet: "message", anchorId: "m2" },
        "p1",
        sessionId,
      );
      await flushMicrotasks();

      // Finish A's two paint frames: A must see !isLatestCall(), drop out without focusing rowA or aborting B.
      await flushFrame();
      await flushFrame();
      expect(document.activeElement).not.toBe(rowA);
      expect(fixture.controller.disclosures.isOpen(cardA)).toBe(false);
      expect(reportError).not.toHaveBeenCalled();

      // Now B finishes loading and paints: B must succeed and focus rowB.
      finishLoadB();
      await flushMicrotasks();
      await flushFrame();
      await flushFrame();
      expect(document.activeElement).toBe(rowB);
      expect(fixture.controller.disclosures.isOpen(cardB)).toBe(true);
      expect(reportError).not.toHaveBeenCalled();
    } finally {
      releaseView();
      fixture.releaseController();
    }
  });

  it("checks isLatestCall after the second tool paint when jump B replaces jump A", async () => {
    const sessionId = "s-replace-second-paint";
    const outerKey = transcriptDisclosureKey.checkpoint("tool-outer-a");
    const innerKey = transcriptDisclosureKey.checkpoint("tool-inner-a");
    const cardB = transcriptDisclosureKey.checkpoint("card-second-paint-b");
    const fixture = createSearchNavigationFixture(sessionId);

    const outer = document.createElement("div");
    outer.dataset.disclosureShell = "true";
    outer.dataset.expanded = "false";
    outer.dataset.disclosureKey = outerKey;
    outer.dataset.toolCallIds = "call-a";
    outer.className = "transcript-viewport-row";

    const rowB = document.createElement("div");
    rowB.dataset.msgId = "m2";
    rowB.dataset.disclosureKey = cardB;
    rowB.className = "transcript-viewport-row";
    rowB.textContent = "second";
    fixture.body.append(outer, rowB);

    let rafQueue: FrameRequestCallback[] = [];
    vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
      rafQueue.push(cb);
      return rafQueue.length;
    });
    const flushFrame = async () => {
      const pending = rafQueue;
      rafQueue = [];
      for (const cb of pending) cb(performance.now());
      await flushMicrotasks();
    };

    let finishLoadB!: () => void;
    const loadB = new Promise<void>((resolve) => {
      finishLoadB = resolve;
    });

    const releaseView = fixture.controller.attachVirtualWindow({
      items: () => [
        {
          kind: "tool",
          key: "t1",
          part: {
            kind: "tool",
            toolCallId: "call-a",
            name: "read_file",
            status: "completed",
            messageId: "m1",
            assistantMessageId: "m1",
          },
        } as never,
        { kind: "user", key: "m2", text: "second" },
      ],
      readingPosition: () => null,
      offsetForPosition: () => null,
      scrollToIndex: vi.fn(),
      scrollToOffset: vi.fn(),
      ensureAnchorLoaded: async (anchor) => {
        if (anchor.anchorId === "m2") await loadB;
      },
      ensureRowLoaded: async () => {},
      readingDay: () => null,
      measureOrigin: () => {},
    });

    try {
      fixture.navigation.revealFromSearch(
        { chicklet: "tool", anchorId: "call-a" },
        "p1",
        sessionId,
      );
      await flushMicrotasks();
      expect(fixture.controller.disclosures.isOpen(outerKey)).toBe(true);

      // Mount the inner tool element before the first paint finishes so revealChicklet enters the second paint.
      const inner = document.createElement("div");
      inner.dataset.toolCallId = "call-a";
      inner.dataset.disclosureKey = innerKey;
      outer.dataset.expanded = "true";
      outer.append(inner);

      // Complete first paint: A now enters the second nextPaint() for inner.
      await flushFrame();
      await flushFrame();
      expect(fixture.controller.disclosures.isOpen(innerKey)).toBe(true);
      expect(rafQueue.length).toBeGreaterThan(0);

      // Jump B replaces A during the second paint.
      fixture.navigation.revealFromSearch(
        { chicklet: "message", anchorId: "m2" },
        "p1",
        sessionId,
      );
      await flushMicrotasks();

      // Complete A's second paint: A must drop out without focusing inner or emitting transcript_row_gone.
      await flushFrame();
      await flushFrame();
      expect(document.activeElement).not.toBe(inner);
      expect(fixture.controller.disclosures.isOpen(innerKey)).toBe(false);
      expect(reportError).not.toHaveBeenCalled();

      // Finish B.
      finishLoadB();
      await flushMicrotasks();
      await flushFrame();
      await flushFrame();
      expect(document.activeElement).toBe(rowB);
      expect(fixture.controller.disclosures.isOpen(cardB)).toBe(true);
      expect(reportError).not.toHaveBeenCalled();
    } finally {
      releaseView();
      fixture.releaseController();
    }
  });

  it("releases pinned tool and allows the next jump in the same chat after a rejected page load", async () => {
    const sessionId = "s-rejected-load";
    const cardNext = transcriptDisclosureKey.checkpoint("card-after-reject");
    const fixture = createSearchNavigationFixture(sessionId);

    const rowNext = document.createElement("div");
    rowNext.dataset.msgId = "m-next";
    rowNext.dataset.disclosureKey = cardNext;
    rowNext.className = "transcript-viewport-row";
    rowNext.textContent = "next row";
    fixture.body.append(rowNext);

    let rejectLoad!: (reason?: unknown) => void;
    const loadPromise = new Promise<void>((_resolve, reject) => {
      rejectLoad = reject;
    });

    const releaseView = fixture.controller.attachVirtualWindow({
      items: () => [{ kind: "user", key: "m-next", text: "next row" }],
      readingPosition: () => null,
      offsetForPosition: () => null,
      scrollToIndex: vi.fn(),
      scrollToOffset: vi.fn(),
      ensureAnchorLoaded: (anchor) =>
        anchor.anchorId === "call-42" ? loadPromise : Promise.resolve(),
      ensureRowLoaded: async () => {},
      readingDay: () => null,
      measureOrigin: () => {},
    });

    try {
      fixture.navigation.revealFromSearch(
        { chicklet: "tool", anchorId: "call-42", path: "src/app.ts" },
        "p1",
        sessionId,
      );
      await flushMicrotasks();
      expect(pinnedRevealTool()).toEqual({
        sessionId,
        toolCallId: "call-42",
        path: "src/app.ts",
      });

      const pageError = new Error("page load failed");
      rejectLoad(pageError);
      await flushMicrotasks(10);

      expect(pinnedRevealTool()).toBeNull();
      expect(reportError).toHaveBeenCalledTimes(1);
      expect(reportError).toHaveBeenCalledWith(pageError);

      // A subsequent jump in the same chat must succeed cleanly after the rejected load.
      reportError.mockClear();
      fixture.navigation.revealFromSearch(
        { chicklet: "message", anchorId: "m-next" },
        "p1",
        sessionId,
      );
      await vi.waitFor(() => {
        expect(document.activeElement).toBe(rowNext);
      });
      expect(fixture.controller.disclosures.isOpen(cardNext)).toBe(true);
      expect(reportError).not.toHaveBeenCalled();
    } finally {
      releaseView();
      fixture.releaseController();
    }
  });

  it("still emits transcript_row_gone when a row is genuinely missing", async () => {
    const sessionId = "s-missing-row";
    const fixture = createSearchNavigationFixture(sessionId);

    const releaseView = fixture.controller.attachVirtualWindow({
      items: () => [],
      readingPosition: () => null,
      offsetForPosition: () => null,
      scrollToIndex: vi.fn(),
      scrollToOffset: vi.fn(),
      ensureAnchorLoaded: async () => {},
      ensureRowLoaded: async () => {},
      readingDay: () => null,
      measureOrigin: () => {},
    });

    vi.spyOn(fixture.controller, "revealAnchor").mockResolvedValue(false);

    try {
      fixture.navigation.revealFromSearch(
        { chicklet: "message", anchorId: "m-gone" },
        "p1",
        sessionId,
      );
      await flushMicrotasks(10);
      expect(reportError).toHaveBeenCalledTimes(1);
      expect(reportError).toHaveBeenCalledWith(
        expect.objectContaining({
          kind: "transcript_row_gone",
        }),
      );
    } finally {
      releaseView();
      fixture.releaseController();
    }
  });
});
