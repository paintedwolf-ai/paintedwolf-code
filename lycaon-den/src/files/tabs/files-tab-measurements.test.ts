// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { FileBufferKey } from "../components/project-files-model.ts";
import { emptyFilesState, type ProjectFilesState } from "../documents/files-buffer-state.ts";
import { createFilesTabMeasurements } from "./files-tab-measurements.ts";

describe("createFilesTabMeasurements", () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it("cancels a pending reveal fallback timer and in-flight tab glide when the user scrolls the tab strip", () => {
    vi.useFakeTimers();
    const rafCallbacks = new Map<number, FrameRequestCallback>();
    let nextRafId = 1;
    vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
      const id = nextRafId++;
      rafCallbacks.set(id, cb);
      return id;
    });
    vi.spyOn(window, "cancelAnimationFrame").mockImplementation((id) => {
      rafCallbacks.delete(id);
    });
    const flushFrame = (now: number) => {
      const batch = [...rafCallbacks.entries()];
      rafCallbacks.clear();
      for (const [, cb] of batch) cb(now);
    };

    const scroller = document.createElement("div");
    const tablist = document.createElement("div");
    const activeTab = document.createElement("button");
    activeTab.className = "den-files-tab";
    const tabKey = "root::a.ts" as FileBufferKey;
    activeTab.dataset.key = tabKey;
    tablist.appendChild(activeTab);
    scroller.appendChild(tablist);
    document.body.appendChild(scroller);

    scroller.scrollLeft = 0;
    vi.spyOn(scroller, "getBoundingClientRect").mockReturnValue(new DOMRect(0, 0, 200, 32));
    vi.spyOn(activeTab, "getBoundingClientRect").mockImplementation(
      () => new DOMRect(500 - scroller.scrollLeft, 0, 100, 32),
    );

    const [aimedKey] = createSignal<FileBufferKey | null>(tabKey);
    const [state] = createSignal<ProjectFilesState>({
      ...emptyFilesState(),
      order: [tabKey],
      activeKey: tabKey,
    });
    let scrollActiveTabIntoView!: () => void;
    const dispose = createRoot((end) => {
      const measured = createFilesTabMeasurements({
        state,
        aimedKey,
        stripOrder: () => [tabKey],
        previousVersionForBuffer: () => false,
        tabsElement: () => tablist,
        scrollerElement: () => scroller,
        tabStripMountEpoch: () => 1,
        setRovingTabKey: vi.fn(),
        setHiddenTabCount: vi.fn(),
        setShowLeadingFade: vi.fn(),
        setShowTrailingFade: vi.fn(),
      });
      scrollActiveTabIntoView = measured.scrollActiveTabIntoView;
      return end;
    });
    flush();

    try {
      // 1. External scroll cancels the 120ms reveal fallback timer before it can snap scrollLeft back.
      scroller.scrollLeft = 0;
      scroller.dispatchEvent(new Event("scroll"));
      vi.advanceTimersByTime(150);
      flushFrame(16);
      expect(scroller.scrollLeft).toBe(0);

      // 2. Explicit scrollActiveTabIntoView starts a glide; external scroll back to 0 cancels the glide.
      scrollActiveTabIntoView();
      flushFrame(16); // rAF schedules glideScrollLeft
      flushFrame(32); // glide first frame (start=0, target=400)
      flushFrame(64); // glide advances partially
      expect(scroller.scrollLeft).toBeGreaterThan(0);

      scroller.scrollLeft = 0;
      scroller.dispatchEvent(new Event("scroll"));
      flushFrame(96);
      flushFrame(300);
      expect(scroller.scrollLeft).toBe(0);
    } finally {
      dispose();
      scroller.remove();
    }
  });

  it("cancels an earlier tab glide when switching to a tab that is already visible", () => {
    vi.useFakeTimers();
    const rafCallbacks = new Map<number, FrameRequestCallback>();
    let nextRafId = 1;
    vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
      const id = nextRafId++;
      rafCallbacks.set(id, cb);
      return id;
    });
    vi.spyOn(window, "cancelAnimationFrame").mockImplementation((id) => {
      rafCallbacks.delete(id);
    });
    const flushFrame = (now: number) => {
      const batch = [...rafCallbacks.entries()];
      rafCallbacks.clear();
      for (const [, cb] of batch) cb(now);
    };

    const scroller = document.createElement("div");
    const tablist = document.createElement("div");
    const visibleKey = "root::visible.ts" as FileBufferKey;
    const farKey = "root::far.ts" as FileBufferKey;
    const visibleTab = document.createElement("button");
    visibleTab.className = "den-files-tab";
    visibleTab.dataset.key = visibleKey;
    const farTab = document.createElement("button");
    farTab.className = "den-files-tab";
    farTab.dataset.key = farKey;
    tablist.append(visibleTab, farTab);
    scroller.appendChild(tablist);
    document.body.appendChild(scroller);

    scroller.scrollLeft = 0;
    vi.spyOn(scroller, "getBoundingClientRect").mockReturnValue(new DOMRect(0, 0, 200, 32));
    vi.spyOn(visibleTab, "getBoundingClientRect").mockImplementation(() => new DOMRect(10, 0, 80, 32));
    vi.spyOn(farTab, "getBoundingClientRect").mockImplementation(
      () => new DOMRect(500 - scroller.scrollLeft, 0, 100, 32),
    );

    const [aimedKey, setAimedKey] = createSignal<FileBufferKey | null>(farKey);
    const [state] = createSignal<ProjectFilesState>({
      ...emptyFilesState(),
      order: [visibleKey, farKey],
      activeKey: farKey,
    });
    let scrollActiveTabIntoView!: () => void;
    const dispose = createRoot((end) => {
      const measured = createFilesTabMeasurements({
        state,
        aimedKey,
        stripOrder: () => [visibleKey, farKey],
        previousVersionForBuffer: () => false,
        tabsElement: () => tablist,
        scrollerElement: () => scroller,
        tabStripMountEpoch: () => 1,
        setRovingTabKey: () => {},
        setHiddenTabCount: () => {},
        setShowLeadingFade: () => {},
        setShowTrailingFade: () => {},
      });
      scrollActiveTabIntoView = measured.scrollActiveTabIntoView;
      return end;
    });
    flush();

    try {
      scrollActiveTabIntoView();
      flushFrame(16);
      flushFrame(32);
      flushFrame(64);
      const midGlide = scroller.scrollLeft;
      expect(midGlide).toBeGreaterThan(0);

      // A second request mid-glide survives the scroll event of the step already painted.
      scrollActiveTabIntoView();
      scroller.dispatchEvent(new Event("scroll"));
      flushFrame(72);
      flushFrame(76);
      flushFrame(90);
      const resumed = scroller.scrollLeft;
      expect(resumed).toBeGreaterThan(midGlide);

      // Choosing an already-visible tab (delta === 0) must cancel the in-flight glide.
      setAimedKey(visibleKey);
      flush();
      scrollActiveTabIntoView();
      flushFrame(106);
      flushFrame(120);
      flushFrame(300);
      expect(scroller.scrollLeft).toBe(resumed);
    } finally {
      dispose();
      scroller.remove();
    }
  });
});
