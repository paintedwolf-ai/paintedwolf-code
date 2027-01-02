// @vitest-environment jsdom
import { OverlayScrollbars } from "overlayscrollbars";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  attachThemedViewportScrollbar,
  DEN_SCROLL_DIRECTION_ATTR,
  verticalScrollbarChromeFor,
} from "./themed-scrollbars.ts";

function waitNextAnimationFrame(): Promise<void> {
  return new Promise((resolve) => {
    window.requestAnimationFrame(() => resolve());
  });
}

async function waitAnimationFrames(count: number): Promise<void> {
  for (let i = 0; i < count; i++) {
    await waitNextAnimationFrame();
  }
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

  it("tracks unforced attribute-only direction changes against opposite CSS after init settles", async () => {
    const host = document.body.appendChild(document.createElement("div"));
    host.style.direction = "ltr";
    host.setAttribute(DEN_SCROLL_DIRECTION_ATTR, "rtl");
    const scrollbars = OverlayScrollbars(host, {});
    try {
      await waitAnimationFrames(2);
      expect(scrollbars.state().directionRTL).toBe(true);

      // Attribute-only flip with no explicit update() and no style mutation.
      host.setAttribute(DEN_SCROLL_DIRECTION_ATTR, "ltr");
      await vi.waitFor(() => {
        expect(scrollbars.state().directionRTL).toBe(false);
      });

      // Reverse attribute-only flip back against opposite inline CSS direction: ltr.
      host.setAttribute(DEN_SCROLL_DIRECTION_ATTR, "rtl");
      await vi.waitFor(() => {
        expect(scrollbars.state().directionRTL).toBe(true);
      });
    } finally {
      scrollbars.destroy();
    }

    // Opposite-CSS mirror: attribute "ltr" wins over inline CSS direction: rtl.
    const host2 = document.body.appendChild(document.createElement("div"));
    host2.style.direction = "rtl";
    host2.setAttribute(DEN_SCROLL_DIRECTION_ATTR, "ltr");
    const scrollbars2 = OverlayScrollbars(host2, {});
    try {
      await waitAnimationFrames(2);
      expect(scrollbars2.state().directionRTL).toBe(false);

      host2.setAttribute(DEN_SCROLL_DIRECTION_ATTR, "rtl");
      await vi.waitFor(() => {
        expect(scrollbars2.state().directionRTL).toBe(true);
      });

      host2.setAttribute(DEN_SCROLL_DIRECTION_ATTR, "ltr");
      await vi.waitFor(() => {
        expect(scrollbars2.state().directionRTL).toBe(false);
      });
    } finally {
      scrollbars2.destroy();
    }
  });

  it("fails autonomous transition when direction attribute observation is omitted, while forced update still reads it", async () => {
    const originalObserve = MutationObserver.prototype.observe;
    let strippedFilterCount = 0;

    vi.spyOn(MutationObserver.prototype, "observe").mockImplementation(function (
      this: MutationObserver,
      target: Node,
      options?: MutationObserverInit,
    ) {
      if (options?.attributeFilter?.includes(DEN_SCROLL_DIRECTION_ATTR)) {
        strippedFilterCount++;
        return originalObserve.call(this, target, {
          ...options,
          attributeFilter: options.attributeFilter.filter((attr) => attr !== DEN_SCROLL_DIRECTION_ATTR),
        });
      }
      return originalObserve.call(this, target, options);
    });

    const host = document.body.appendChild(document.createElement("div"));
    host.style.direction = "ltr";
    host.setAttribute(DEN_SCROLL_DIRECTION_ATTR, "rtl");
    const scrollbars = OverlayScrollbars(host, {});
    try {
      await waitAnimationFrames(2);
      expect(strippedFilterCount).toBeGreaterThan(0);
      expect(scrollbars.state().directionRTL).toBe(true);

      // Without observer registration for the attribute, unforced change does not propagate.
      host.setAttribute(DEN_SCROLL_DIRECTION_ATTR, "ltr");
      await waitAnimationFrames(4);
      expect(scrollbars.state().directionRTL).toBe(true);

      // Explicit forced update still rediscovers the attribute via the separate getter.
      scrollbars.update(true);
      expect(scrollbars.state().directionRTL).toBe(false);
    } finally {
      scrollbars.destroy();
    }
  });

  it("observes native scroll without delayed eager geometry reads across controlled frames, while explicit update moves and reverses", async () => {
    const host = document.body.appendChild(document.createElement("div"));
    const content = host.appendChild(document.createElement("div"));
    content.textContent = "scrollable";
    const onScroll = vi.fn();

    const scrollbars = OverlayScrollbars(
      host,
      {
        overflow: { x: "hidden", y: "scroll" },
        scrollbars: { autoHide: "scroll", autoHideDelay: 1000 },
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
      await waitAnimationFrames(2);
      expect(scrollbars.state().overflowAmount.y).toBe(800);
      expect(scrollbarVertical.scrollbar.style.getPropertyValue("--os-scroll-percent")).toBe("0");
      expect(scrollbarVertical.scrollbar.classList.contains("os-scrollbar-auto-hide-hidden")).toBe(true);

      // Dispatch a native scroll and wait several animation frames.
      // Auto-hide interaction runs, yet no delayed eager geometry reads or handle moves occur.
      scrollTopReads = 0;
      scrollHeightReads = 0;
      onScroll.mockClear();
      currentScrollTop = 400;
      viewport.dispatchEvent(new Event("scroll"));
      await waitAnimationFrames(4);

      expect(onScroll).toHaveBeenCalledTimes(1);
      expect(scrollbarVertical.scrollbar.classList.contains("os-scrollbar-auto-hide-hidden")).toBe(false);
      expect(scrollTopReads).toBe(0);
      expect(scrollHeightReads).toBe(0);
      expect(scrollbarVertical.scrollbar.style.getPropertyValue("--os-scroll-percent")).toBe("0");

      // Explicit update exercises the library handle-offset refresh path forward and back.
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

  it("withholds delayed geometry reads and handle movement across controlled frames until the host scheduler runs forward and reverse", async () => {
    const host = document.body.appendChild(document.createElement("div"));
    const viewport = host.appendChild(document.createElement("div"));
    const content = viewport.appendChild(document.createElement("div"));
    content.textContent = "scrollable";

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

    const scheduled: Array<() => void> = [];
    const detach = attachThemedViewportScrollbar(host, viewport, {
      axis: "y",
      schedule(read, write) {
        scheduled.push(() => write(read()));
      },
    });

    try {
      await waitAnimationFrames(2);
      const vertical = verticalScrollbarChromeFor(host);
      expect(vertical).toBeDefined();
      const scrollbar = vertical!.scrollbar;
      expect(scrollbar.style.getPropertyValue("--os-scroll-percent")).toBe("0");

      // Forward scroll: withhold scheduler across 4 frames -> no delayed reads or movement.
      currentScrollTop = 400;
      viewport.dispatchEvent(new Event("scroll"));
      scrollTopReads = 0;
      scrollHeightReads = 0;
      await waitAnimationFrames(4);
      expect(scheduled).toHaveLength(1);
      expect(scrollTopReads).toBe(0);
      expect(scrollHeightReads).toBe(0);
      expect(scrollbar.style.getPropertyValue("--os-scroll-percent")).toBe("0");

      scheduled.shift()!();
      expect(scrollTopReads).toBeGreaterThan(0);
      expect(scrollHeightReads).toBeGreaterThan(0);
      expect(scrollbar.style.getPropertyValue("--os-scroll-percent")).toBe("0.5");

      // Reverse scroll: withhold scheduler across 4 frames -> no delayed reads or movement.
      currentScrollTop = 100;
      viewport.dispatchEvent(new Event("scroll"));
      scrollTopReads = 0;
      scrollHeightReads = 0;
      await waitAnimationFrames(4);
      expect(scheduled).toHaveLength(1);
      expect(scrollTopReads).toBe(0);
      expect(scrollHeightReads).toBe(0);
      expect(scrollbar.style.getPropertyValue("--os-scroll-percent")).toBe("0.5");

      scheduled.shift()!();
      expect(scrollTopReads).toBeGreaterThan(0);
      expect(scrollHeightReads).toBeGreaterThan(0);
      expect(scrollbar.style.getPropertyValue("--os-scroll-percent")).toBe("0.125");
    } finally {
      detach();
    }
  });
});
