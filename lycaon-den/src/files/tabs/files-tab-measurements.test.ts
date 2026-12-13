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
});
