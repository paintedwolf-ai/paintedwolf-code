import { render } from "@solidjs/testing-library";
import { createRoot, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from "vitest";
import {
  createTranscriptViewportController,
  registerTranscriptViewport,
  TranscriptViewportProvider,
} from "../../chat/stream/transcript-viewport.tsx";
import {
  installViewportFixtureCleanup, runtime, streamFixture, toolItem, userItem, virtualWindow,
} from "../../chat/stream/transcript-viewport-test-fixture.ts";
import { clearRevealHighlight } from "../../chat/transcript/presentation/reveal-highlight.ts";
import {
  TranscriptDisclosurePanel,
  TranscriptDisclosureShell,
  useTranscriptDisclosure,
} from "../../chat/transcript/presentation/transcript-disclosure.tsx";
import { transcriptDisclosureKey } from "../../chat/transcript/presentation/transcript-disclosure-key.ts";
import * as reveal from "../../chat/transcript/presentation/transcript-reveal.ts";
import type { TranscriptRevealAnchor } from "../../chat/transcript/presentation/transcript-reveal-target.ts";
import { createProjectsStore } from "../../store/projects-store.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { REVEAL_FLASH_MS } from "../../ui/reveal-flash.ts";
import { createShellSearchNavigation } from "./shell-search-navigation.ts";

const reportError = vi.fn();
vi.mock("../../platform/connection/app-connection.ts", async (original) => ({
  ...await original<typeof import("../../platform/connection/app-connection.ts")>(),
  noticeReporterFor: () => ({ reportError }),
}));

beforeEach(() => { vi.useFakeTimers(); });
afterEach(() => {
  clearRevealHighlight();
  reportError.mockClear();
  document.body.replaceChildren();
  vi.restoreAllMocks();
  vi.useRealTimers();
});

function deferredLoad() {
  let finish: () => void = () => { throw new Error("Load not initialized"); };
  let fail: (reason: Error) => void = finish;
  const pending = new Promise<void>((resolve, reject) => {
    finish = resolve;
    fail = reject;
  });
  return { pending, finish, fail };
}

async function paint() {
  await vi.advanceTimersByTimeAsync(0);
  flush();
  vi.advanceTimersToNextFrame();
  vi.advanceTimersToNextFrame();
  await vi.advanceTimersByTimeAsync(0);
  flush();
}

const cardA = transcriptDisclosureKey.checkpoint("first");
const cardB = transcriptDisclosureKey.checkpoint("second");
const first = { chicklet: "message", anchorId: "m1" } as const;
const second = { chicklet: "message", anchorId: "m2" } as const;
const tool = { chicklet: "tool", anchorId: "call-a", path: "src/app.ts" } as const;

function fixture(sessionId: string, held?: string, viewportStream?: HTMLElement) {
  const load = deferredLoad();
  const stream = viewportStream ?? document.createElement("div");
  stream.className = "den-chat-stream";
  stream.dataset.sessionId = sessionId;
  document.body.append(stream);
  const row = (id: string) => {
    const element = document.createElement("div");
    element.dataset.msgId = id;
    element.dataset.disclosureKey = id === "m1" ? cardA : cardB;
    element.textContent = `payload ${id}`;
    stream.append(element);
    return element;
  };
  const rowA = row("m1");
  const rowB = row("m2");
  const controller = createTranscriptViewportController({ sessionId: () => sessionId });
  controller.attachStream(stream);
  onTestFinished(registerTranscriptViewport(controller));
  if (!viewportStream) vi.spyOn(controller, "ensureVisible").mockImplementation(() => {});
  const scrollToIndex = vi.fn();
  const ensureAnchorLoaded = vi.fn((anchor: TranscriptRevealAnchor) =>
    anchor.anchorId === held ? load.pending : Promise.resolve(),
  );
  onTestFinished(controller.attachVirtualWindow(virtualWindow({
    items: () => [userItem("m1"), userItem("m2"), toolItem("t1", "call-a")],
    ensureAnchorLoaded,
    scrollToIndex,
  })));
  const navigation = createRoot((dispose) => {
    onTestFinished(dispose);
    return createShellSearchNavigation({
      shell: createShellStore("connected"),
      recents: createRecentsStore(),
      projects: createProjectsStore(() => null, { onProjectEvent: () => vi.fn() }),
      activeProject: () => undefined,
      activeChat: () => ({ projectId: "p1", sessionId }),
      closeSearch: vi.fn(), closeLauncher: vi.fn(), showProjects: vi.fn(), openProject: vi.fn(),
      resumeSession: vi.fn(async () => true), openWorkers: vi.fn(), openWorklog: vi.fn(),
      setNav: vi.fn(), attentionIndex: () => new Map(), securityScannersFeatureOn: () => true,
      routeToStage: vi.fn(), selectSettingsSection: vi.fn(), openSettings: vi.fn(),
      openStageWithPlacement: vi.fn(), openConfiguration: vi.fn(), goHome: vi.fn(),
    });
  });
  const calls = vi.spyOn(reveal, "revealChicklet");
  const jump = (anchor: TranscriptRevealAnchor) => {
    navigation.revealFromSearch(anchor, "p1", sessionId);
    flush();
    const result = calls.mock.results.at(-1);
    if (result?.type !== "return") throw new Error("Search did not start a reveal");
    return result.value;
  };
  return { controller, stream, rowA, rowB, jump, load, ensureAnchorLoaded, scrollToIndex };
}

it("keeps the newer jump focused when an earlier row mounts late", async () => {
  const { controller, stream, rowA, rowB, jump, scrollToIndex } = fixture("late-mount");
  rowA.remove();
  const a = jump(first);
  await vi.advanceTimersByTimeAsync(0);
  expect(scrollToIndex).toHaveBeenCalledWith(0, { align: "start" });
  const b = jump(second);
  await paint();
  expect(await b).toBe("revealed");
  stream.prepend(rowA);
  expect(await a).toBe("superseded");
  expect(reportError).not.toHaveBeenCalled();
  expect(document.activeElement).toBe(rowB);
  expect(controller.disclosures.isOpen(cardB)).toBe(true);
  expect(controller.disclosures.isOpen(cardA)).toBe(false);
});

it.each(["first", "nested"])("releases a replaced jump during the %s paint", async (phase) => {
  const { controller, stream, rowA, rowB, jump, load } = fixture(`paint-${phase}`, "m2");
  const innerKey = transcriptDisclosureKey.checkpoint("nested");
  function ToolCard() {
    const disclosure = useTranscriptDisclosure(() => cardA);
    return (
      <TranscriptDisclosureShell disclosure={disclosure} data-tool-call-ids="call-a">
        <TranscriptDisclosurePanel disclosure={disclosure}>
          <div data-tool-call-id="call-a" data-disclosure-key={innerKey} />
        </TranscriptDisclosurePanel>
      </TranscriptDisclosureShell>
    );
  }
  const nested = phase === "nested";
  if (nested) {
    const host = document.createElement("div");
    stream.append(host);
    render(() => <TranscriptViewportProvider value={controller}><ToolCard /></TranscriptViewportProvider>,
      { container: host });
    expect(host.querySelector("[data-tool-call-id]")).toBeNull();
  }
  const a = jump(nested ? tool : first);
  await vi.advanceTimersByTimeAsync(0);
  flush();
  expect(controller.disclosures.isOpen(cardA)).toBe(true);
  if (nested) {
    await paint();
    expect(controller.disclosures.isOpen(innerKey)).toBe(true);
    expect(reveal.pinnedRevealTool()?.toolCallId).toBe("call-a");
  }
  const target = nested ? stream.querySelector("[data-tool-call-id]") : rowA;
  expect(target).not.toBeNull();
  const b = jump(second);
  await paint();
  expect(await a).toBe("superseded");
  expect(document.activeElement).not.toBe(target);
  expect(controller.disclosures.isOpen(cardA)).toBe(false);
  expect(controller.disclosures.isOpen(innerKey)).toBe(false);
  expect(reveal.pinnedRevealTool()).toBeNull();
  load.finish();
  await paint();
  expect(await b).toBe("revealed");
  expect(document.activeElement).toBe(rowB);
  expect(controller.disclosures.isOpen(cardB)).toBe(true);
  expect(reportError).not.toHaveBeenCalled();
});

it.each(["flash", "highlight"])("releases the old %s without cancelling a newer load", async (effect) => {
  const { controller, jump, load, rowB, ensureAnchorLoaded } = fixture(`cleanup-${effect}`, "m2");
  const a = jump({ ...first, matchText: effect === "highlight" ? "payload" : undefined });
  await paint();
  expect(await a).toBe("revealed");
  expect(controller.disclosures.isOpen(cardA)).toBe(true);
  const b = jump(second);
  expect(ensureAnchorLoaded).toHaveBeenLastCalledWith(second);
  if (effect === "highlight") expect(clearRevealHighlight()).toBe(true);
  else await vi.advanceTimersByTimeAsync(REVEAL_FLASH_MS);
  expect(controller.disclosures.isOpen(cardA)).toBe(false);
  load.finish();
  await paint();
  expect(await b).toBe("revealed");
  expect(document.activeElement).toBe(rowB);
  expect(controller.disclosures.isOpen(cardB)).toBe(true);
  expect(reportError).not.toHaveBeenCalled();
});

it.each(["loaded", "rejected"])("ignores a %s search after a direct transcript jump", async (result) => {
  const { controller, jump, load, scrollToIndex } = fixture(`direct-${result}`, "call-a");
  const a = jump(tool);
  expect(reveal.pinnedRevealTool()?.toolCallId).toBe("call-a");
  await controller.revealAnchor(second);
  expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "start" });
  if (result === "loaded") load.finish();
  else load.fail(new Error("obsolete page"));
  await expect(a).resolves.toBe("superseded");
  expect(scrollToIndex).toHaveBeenCalledOnce();
  expect(reveal.pinnedRevealTool()).toBeNull();
  expect(reportError).not.toHaveBeenCalled();
});

describe("search in a scrolling transcript", () => {
  installViewportFixtureCleanup();

  it.each(["jump to latest", "End", "resume following"])("keeps the latest messages in view when a held search finishes after %s", async (action) => {
    const { stream, scrollTo, resize } = streamFixture({ content: 1_000, scrollTop: 700 });
    const { controller, jump, load, rowB, ensureAnchorLoaded, scrollToIndex } = fixture("latest", "m1", stream);
    onTestFinished(controller.bindRuntime(runtime("latest")));
    const search = jump(first);
    expect(ensureAnchorLoaded).toHaveBeenCalledExactlyOnceWith(first);
    expect(controller.following()).toBe(false);
    scrollTo(200);
    expect(stream.scrollTop).toBe(200);

    rowB.tabIndex = -1;
    rowB.focus();
    if (action === "End") {
      const end = new KeyboardEvent("keydown", { key: "End", bubbles: true, cancelable: true });
      rowB.dispatchEvent(end);
      expect(end.defaultPrevented).toBe(true);
    } else if (action === "resume following") {
      controller.resumeFollowing();
    } else {
      controller.jumpToTail(false);
    }
    expect(stream.scrollTop).toBe(700);
    load.finish();
    await paint();
    const result = await search;
    await paint();

    expect(scrollToIndex).not.toHaveBeenCalled();
    expect(document.activeElement).toBe(rowB);
    expect(controller.following()).toBe(true);
    expect(stream.scrollTop).toBe(700);
    resize(1_200);
    expect(stream.scrollTop).toBe(900);
    expect(result).toBe("superseded");
    expect(reportError).not.toHaveBeenCalled();
  });
});

it("honors a direct transcript jump after a search has started painting", async () => {
  const { controller, jump, rowA } = fixture("direct-paint");
  const a = jump(first);
  await vi.advanceTimersByTimeAsync(0);
  expect(controller.disclosures.isOpen(cardA)).toBe(true);
  await controller.revealAnchor(second);
  await paint();
  expect(await a).toBe("superseded");
  expect(document.activeElement).not.toBe(rowA);
  expect(controller.disclosures.isOpen(cardA)).toBe(false);
  expect(reportError).not.toHaveBeenCalled();
});

it("suppresses an obsolete load error after a newer search succeeds", async () => {
  const { jump, load, rowB } = fixture("obsolete-load", "call-a");
  const a = jump(tool);
  const b = jump(second);
  await paint();
  expect(await b).toBe("revealed");
  load.fail(new Error("obsolete page"));
  await expect(a).resolves.toBe("superseded");
  expect(reveal.pinnedRevealTool()).toBeNull();
  expect(document.activeElement).toBe(rowB);
  expect(reportError).not.toHaveBeenCalled();
});

it("reports a current load failure, releases the pin and permits the next jump", async () => {
  const { controller, jump, load, rowB } = fixture("rejected-load", "call-a");
  const a = jump(tool);
  expect(reveal.pinnedRevealTool()).toEqual({
    sessionId: "rejected-load", toolCallId: "call-a", path: "src/app.ts",
  });
  const error = new Error("page load failed");
  load.fail(error);
  await expect(a).rejects.toBe(error);
  expect(reveal.pinnedRevealTool()).toBeNull();
  expect(reportError).toHaveBeenCalledExactlyOnceWith(error);
  const b = jump(second);
  await paint();
  expect(await b).toBe("revealed");
  expect(document.activeElement).toBe(rowB);
  expect(controller.disclosures.isOpen(cardB)).toBe(true);
  expect(reportError).toHaveBeenCalledOnce();
});

it("reports a genuinely absent row after the streaming window closes", async () => {
  const { jump } = fixture("missing");
  const a = jump({ chicklet: "message", anchorId: "gone" });
  await vi.advanceTimersByTimeAsync(6100);
  expect(await a).toBe("missing");
  expect(reportError).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ kind: "transcript_row_gone" }));
});
