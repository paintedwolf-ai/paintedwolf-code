// @vitest-environment jsdom
import { OverlayScrollbars } from "overlayscrollbars";
import { afterEach, describe, expect, it, vi } from "vitest";
import { DEN_SCROLL_DIRECTION_ATTR } from "./themed-scrollbars.ts";

describe("OverlayScrollbars direction and deferred measure patch", () => {
  afterEach(() => {
    vi.restoreAllMocks();
    document.body.replaceChildren();
  });

  it("takes direction from the published attribute, at init and when it changes", async () => {
    const host = document.body.appendChild(document.createElement("div"));
    // A computed-style read would see this and answer left-to-right.
    host.style.direction = "ltr";
    host.setAttribute(DEN_SCROLL_DIRECTION_ATTR, "rtl");
    const scrollbars = OverlayScrollbars(host, {});
    try {
      expect(scrollbars.state().directionRTL).toBe(true);
      host.setAttribute(DEN_SCROLL_DIRECTION_ATTR, "ltr");
      await vi.waitFor(() => expect(scrollbars.state().directionRTL).toBe(false));
    } finally {
      scrollbars.destroy();
    }
  });

  it("defers scroll-driven geometry reads and handle updates until the host measure phase", () => {
    const rafQueue: FrameRequestCallback[] = [];
    vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
      rafQueue.push(cb);
      return rafQueue.length;
    });
    vi.spyOn(window, "cancelAnimationFrame").mockImplementation(() => undefined);

    const host = document.body.appendChild(document.createElement("div"));
    const content = host.appendChild(document.createElement("div"));
    content.textContent = "scrollable";

    const scrollbars = OverlayScrollbars(host, {
      overflow: { x: "hidden", y: "scroll" },
      scrollbars: { autoHide: "never" },
    });

    try {
      const { viewport, scrollbarVertical } = scrollbars.elements();
      let currentScrollTop = 0;
      let scrollTopReads = 0;
      let scrollHeightReads = 0;

      Object.defineProperty(host, "clientHeight", { configurable: true, value: 200 });
      Object.defineProperty(host, "offsetHeight", { configurable: true, value: 200 });
      Object.defineProperty(viewport, "clientHeight", { configurable: true, value: 200 });
      Object.defineProperty(viewport, "offsetHeight", { configurable: true, value: 200 });
      Object.defineProperty(viewport, "scrollHeight", {
        configurable: true,
        get() {
          scrollHeightReads++;
          return 1000;
        },
      });
      Object.defineProperty(viewport, "scrollTop", {
        configurable: true,
        get() {
          scrollTopReads++;
          return currentScrollTop;
        },
        set(next: number) {
          currentScrollTop = next;
        },
      });
      Object.defineProperty(scrollbarVertical.scrollbar, "offsetHeight", { configurable: true, value: 200 });
      Object.defineProperty(scrollbarVertical.track, "clientHeight", { configurable: true, value: 200 });
      Object.defineProperty(scrollbarVertical.handle, "offsetHeight", { configurable: true, value: 40 });

      // Host establishes initial geometry via update(true).
      scrollbars.update(true);
      const initialCss = scrollbarVertical.handle.style.cssText;
      const initialOverflow = scrollbars.state().overflowAmount.y;
      expect(initialOverflow).toBe(800);

      // Reset read counters and dispatch a native scroll event + flush its rAF callback.
      // With the patch, the library's scroll listener does NOT synchronously read scrollTop
      // or scrollHeight or rewrite the handle's offset; geometry waits for the host phase.
      scrollTopReads = 0;
      scrollHeightReads = 0;
      currentScrollTop = 400;
      viewport.dispatchEvent(new Event("scroll"));
      while (rafQueue.length > 0) rafQueue.shift()!(performance.now());

      expect(scrollTopReads).toBe(0);
      expect(scrollHeightReads).toBe(0);
      expect(scrollbarVertical.handle.style.cssText).toBe(initialCss);

      // Host-deferred measure phase performs the geometry reads and updates library state.
      scrollbars.update(true);
      expect(scrollTopReads).toBeGreaterThan(0);
      expect(scrollHeightReads).toBeGreaterThan(0);
      expect(scrollbars.state().overflowAmount.y).toBe(800);
    } finally {
      scrollbars.destroy();
    }
  });
});
