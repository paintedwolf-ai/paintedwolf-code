// @vitest-environment jsdom
import { OverlayScrollbars } from "overlayscrollbars";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  attachThemedViewportScrollbar,
  DEN_SCROLL_DIRECTION_ATTR,
  verticalScrollbarChromeFor,
} from "./themed-scrollbars.ts";

function installBoundedRaf() {
  let nextId = 1;
  const callbacks = new Map<number, FrameRequestCallback>();
  vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
    const id = nextId++;
    callbacks.set(id, cb);
    return id;
  });
  vi.spyOn(window, "cancelAnimationFrame").mockImplementation((id) => {
    callbacks.delete(id);
  });
  return {
    drain(maxFrames = 16): number {
      let ran = 0;
      for (let frame = 0; frame < maxFrames && callbacks.size > 0; frame++) {
        const batch = [...callbacks.entries()];
        callbacks.clear();
        for (const [, cb] of batch) {
          ran++;
          cb(performance.now());
        }
      }
      return ran;
    },
  };
}

function attachVerticalGeometry(
  host: HTMLElement,
  viewport: HTMLElement,
  getScrollTop: () => number,
  setScrollTop: (next: number) => void,
  onRead?: { scrollTop?: () => void; scrollHeight?: () => void },
): void {
  Object.defineProperty(host, "clientHeight", { configurable: true, value: 200 });
  Object.defineProperty(host, "offsetHeight", { configurable: true, value: 200 });
  Object.defineProperty(viewport, "clientHeight", { configurable: true, value: 200 });
  Object.defineProperty(viewport, "offsetHeight", { configurable: true, value: 200 });
  Object.defineProperty(viewport, "scrollHeight", {
    configurable: true,
    get() {
      onRead?.scrollHeight?.();
      return 1000;
    },
  });
  Object.defineProperty(viewport, "scrollTop", {
    configurable: true,
    get() {
      onRead?.scrollTop?.();
      return getScrollTop();
    },
    set(next: number) {
      setScrollTop(next);
    },
  });
}

describe("OverlayScrollbars direction and deferred measure patch", () => {
  afterEach(() => {
    vi.restoreAllMocks();
    document.body.replaceChildren();
  });

  it("takes direction from the published attribute, at init and when it changes", async () => {
    const host = document.body.appendChild(document.createElement("div"));
    host.setAttribute(DEN_SCROLL_DIRECTION_ATTR, "rtl");
    const scrollbars = OverlayScrollbars(host, {});
    try {
      expect(scrollbars.state().directionRTL).toBe(true);
      host.setAttribute(DEN_SCROLL_DIRECTION_ATTR, "ltr");
      await Promise.resolve();
      scrollbars.update(true);
      expect(scrollbars.state().directionRTL).toBe(false);
    } finally {
      scrollbars.destroy();
    }
  });

  it("observes native scroll on the viewport without eagerly moving the handle, while explicit update moves and reverses it", async () => {
    const raf = installBoundedRaf();
    // overlayscrollbars captures window.requestAnimationFrame at module evaluation time.
    vi.resetModules();
    const { OverlayScrollbars: IsolatedOverlayScrollbars } = await import("overlayscrollbars");
    const host = document.body.appendChild(document.createElement("div"));
    const content = host.appendChild(document.createElement("div"));
    content.textContent = "scrollable";
    const onScroll = vi.fn();

    const scrollbars = IsolatedOverlayScrollbars(
      host,
      {
        overflow: { x: "hidden", y: "scroll" },
        scrollbars: { autoHide: "scroll" },
      },
      { scroll: onScroll },
    );

    try {
      const { viewport, scrollbarVertical } = scrollbars.elements();
      let currentScrollTop = 0;
      let scrollTopReads = 0;
      let scrollHeightReads = 0;

      attachVerticalGeometry(
        host,
        viewport,
        () => currentScrollTop,
        (next) => {
          currentScrollTop = next;
        },
        {
          scrollTop: () => {
            scrollTopReads++;
          },
          scrollHeight: () => {
            scrollHeightReads++;
          },
        },
      );
      Object.defineProperty(scrollbarVertical.scrollbar, "offsetHeight", { configurable: true, value: 200 });
      Object.defineProperty(scrollbarVertical.track, "clientHeight", { configurable: true, value: 200 });
      Object.defineProperty(scrollbarVertical.handle, "offsetHeight", { configurable: true, value: 40 });

      scrollbars.update(true);
      raf.drain();
      expect(scrollbars.state().overflowAmount.y).toBe(800);
      expect(scrollbarVertical.scrollbar.style.getPropertyValue("--os-scroll-percent")).toBe("0");

      // Dispatch a native scroll on the real viewport and drain bounded rAFs.
      // The library's scroll listener fires (onScroll + autoHide visibility),
      // yet does NOT read scrollTop/scrollHeight or advance --os-scroll-percent.
      scrollTopReads = 0;
      scrollHeightReads = 0;
      onScroll.mockClear();
      currentScrollTop = 400;
      viewport.dispatchEvent(new Event("scroll"));
      const framesRan = raf.drain();

      expect(onScroll).toHaveBeenCalledTimes(1);
      expect(framesRan).toBeGreaterThan(0);
      expect(scrollbarVertical.scrollbar.classList.contains("os-scrollbar-visible")).toBe(true);
      expect(scrollTopReads).toBe(0);
      expect(scrollHeightReads).toBe(0);
      expect(scrollbarVertical.scrollbar.style.getPropertyValue("--os-scroll-percent")).toBe("0");

      // Positive discriminator: running the library's handle-offset refresh path
      // via update(true) reads geometry and moves --os-scroll-percent forward and back.
      scrollbars.update(true);
      expect(scrollTopReads).toBeGreaterThan(0);
      expect(scrollHeightReads).toBeGreaterThan(0);
      expect(scrollbarVertical.scrollbar.style.getPropertyValue("--os-scroll-percent")).toBe("0.5");

      currentScrollTop = 100;
      scrollbars.update(true);
      expect(scrollbarVertical.scrollbar.style.getPropertyValue("--os-scroll-percent")).toBe("0.125");
    } finally {
      scrollbars.destroy();
    }
  });

  it("defers vertical handle displacement and reversal to the host scheduler in themed viewport integration", () => {
    const raf = installBoundedRaf();
    const host = document.body.appendChild(document.createElement("div"));
    const viewport = host.appendChild(document.createElement("div"));
    const content = viewport.appendChild(document.createElement("div"));
    content.textContent = "scrollable";

    let currentScrollTop = 0;
    attachVerticalGeometry(host, viewport, () => currentScrollTop, (next) => {
      currentScrollTop = next;
    });

    const scheduled: Array<() => void> = [];
    const detach = attachThemedViewportScrollbar(host, viewport, {
      axis: "y",
      schedule(read, write) {
        scheduled.push(() => write(read()));
      },
    });

    try {
      const vertical = verticalScrollbarChromeFor(host);
      expect(vertical).toBeDefined();
      const scrollbar = vertical!.scrollbar;
      expect(scrollbar.style.getPropertyValue("--os-scroll-percent")).toBe("0");

      // Forward scroll: library rAF flush leaves handle at 0 until host scheduler runs.
      currentScrollTop = 400;
      viewport.dispatchEvent(new Event("scroll"));
      raf.drain();
      expect(scheduled).toHaveLength(1);
      expect(scrollbar.style.getPropertyValue("--os-scroll-percent")).toBe("0");

      scheduled.shift()!();
      expect(scrollbar.style.getPropertyValue("--os-scroll-percent")).toBe("0.5");

      // Reversal: library rAF flush leaves handle at 0.5 until host scheduler runs.
      currentScrollTop = 100;
      viewport.dispatchEvent(new Event("scroll"));
      raf.drain();
      expect(scheduled).toHaveLength(1);
      expect(scrollbar.style.getPropertyValue("--os-scroll-percent")).toBe("0.5");

      scheduled.shift()!();
      expect(scrollbar.style.getPropertyValue("--os-scroll-percent")).toBe("0.125");
    } finally {
      detach();
    }
  });
});
