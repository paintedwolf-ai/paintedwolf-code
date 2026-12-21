import { vi } from "vitest";
import { configure } from "@solidjs/testing-library";
import { VITEST_ASYNC_TIMEOUT_MS } from "./src/test/vitest-timeouts.ts";

configure({ asyncUtilTimeout: VITEST_ASYNC_TIMEOUT_MS });

/** Supply zero geometry for editor range measurements. */
if (typeof Range !== "undefined") {
  const emptyRect = (): DOMRect =>
    ({
      x: 0,
      y: 0,
      left: 0,
      top: 0,
      right: 0,
      bottom: 0,
      width: 0,
      height: 0,
      toJSON: () => ({}),
    }) as DOMRect;
  if (typeof Range.prototype.getClientRects !== "function") {
    Range.prototype.getClientRects = function getClientRects() {
      return [] as unknown as DOMRectList;
    };
  }
  if (typeof Range.prototype.getBoundingClientRect !== "function") {
    Range.prototype.getBoundingClientRect = function getBoundingClientRect() {
      return emptyRect();
    };
  }
}

/** Supply deterministic canvas text measurements. */
if (typeof HTMLCanvasElement !== "undefined") {
  HTMLCanvasElement.prototype.getContext = vi.fn(
    () =>
      ({
        measureText: vi.fn(() => ({ width: 100 })),
        font: "",
      }) as unknown as CanvasRenderingContext2D,
  ) as typeof HTMLCanvasElement.prototype.getContext;
}

/** ResizeObserver is absent in the test DOM. */
if (typeof globalThis.ResizeObserver === "undefined") {
  globalThis.ResizeObserver = class ResizeObserver {
    constructor(_cb: ResizeObserverCallback) {}
    observe() {}
    unobserve() {}
    disconnect() {}
  } as typeof ResizeObserver;
}

/** Supply reveal behavior absent from the test DOM. */
if (
  typeof Element !== "undefined" &&
  typeof Element.prototype.scrollIntoView !== "function"
) {
  Element.prototype.scrollIntoView = function scrollIntoView() {};
}
