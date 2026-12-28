// @vitest-environment jsdom
import { EditorView } from "@codemirror/view";
import { afterEach, describe, expect, it, vi } from "vitest";

type ScrollAnchorInternals = {
  measure(flush?: boolean): void;
  viewState: {
    editorHeight: number;
    scrollParent: HTMLElement | null;
    scrollOffset: number;
    scrollAnchorPos: number;
    scrollAnchorHeight: number;
  };
};

let view: EditorView | undefined;

afterEach(() => {
  view?.destroy();
  view = undefined;
  document.body.replaceChildren();
});

function rect(top: number, height: number): DOMRect {
  return {
    top,
    bottom: top + height,
    left: 0,
    right: 800,
    width: 800,
    height,
    x: 0,
    y: top,
    toJSON: () => ({}),
  };
}

function applyLineRects(instance: EditorView, heights: number[]): void {
  const lines = [...instance.contentDOM.querySelectorAll<HTMLElement>(".cm-line")];
  let y = 0;
  for (let i = 0; i < lines.length; i++) {
    const h = heights[i] ?? 20;
    const top = y;
    lines[i]!.getBoundingClientRect = () => rect(top, h);
    y += h;
  }
  instance.contentDOM.getBoundingClientRect = () => rect(0, y);
}

function mountScrollableEditor(initialFirstLineHeight: number): EditorView {
  const parent = document.body.appendChild(document.createElement("div"));
  const doc = Array.from({ length: 120 }, (_, i) => `line ${i + 1}`).join("\n");
  const instance = new EditorView({ doc, parent });
  const scroller = instance.scrollDOM;
  scroller.style.overflowY = "auto";
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 300 });
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 3000 });
  scroller.getBoundingClientRect = () => rect(0, 300);
  const heights = Array.from({ length: 120 }, (_, i) => (i === 0 ? initialFirstLineHeight : 20));
  applyLineRects(instance, heights);
  return instance;
}

describe("CodeMirror view patch scroll-anchor correction", () => {
  function runAnchorCorrection(opts: {
    initialTop: number;
    initialFirstLineHeight: number;
    nextFirstLineHeight: number;
    interveningNativeDelta: number;
  }) {
    view = mountScrollableEditor(opts.initialFirstLineHeight);
    const scroller = view.scrollDOM;
    const internals = view as unknown as ScrollAnchorInternals;

    let currentTop = opts.initialTop;
    let trackIntervening = false;
    let interveningApplied = false;
    const scrollByCalls: Array<[number, number]> = [];
    const directScrollTopWrites: number[] = [];

    Object.defineProperty(scroller, "scrollTop", {
      configurable: true,
      get() {
        return currentTop;
      },
      set(next: number) {
        directScrollTopWrites.push(next);
        currentTop = next;
      },
    });
    scroller.scrollBy = vi.fn((xOrOptions: number | ScrollToOptions, y?: number) => {
      if (trackIntervening && !interveningApplied && opts.interveningNativeDelta !== 0) {
        interveningApplied = true;
        currentTop += opts.interveningNativeDelta;
      }
      const dy = typeof xOrOptions === "number" ? (y ?? 0) : (xOrOptions.top ?? 0);
      const dx = typeof xOrOptions === "number" ? xOrOptions : (xOrOptions.left ?? 0);
      scrollByCalls.push([dx, dy]);
      currentTop += dy;
    }) as typeof scroller.scrollBy;

    // First measure establishes baseline line heights from real .cm-line DOM rects.
    internals.measure(true);
    currentTop = opts.initialTop;
    scrollByCalls.length = 0;
    directScrollTopWrites.length = 0;
    trackIntervening = true;

    // Pick a rendered anchor line below line 1 and mutate line 1's rendered DOM height.
    const anchorPos = view.state.doc.line(20).from;
    const baselineAnchorTop = view.lineBlockAt(anchorPos).top;
    const nextHeights = Array.from({ length: 120 }, (_, i) => (i === 0 ? opts.nextFirstLineHeight : 20));
    applyLineRects(view, nextHeights);

    internals.viewState.editorHeight = 300;
    internals.viewState.scrollParent = scroller;
    internals.viewState.scrollOffset = opts.initialTop;
    internals.viewState.scrollAnchorPos = anchorPos;
    internals.viewState.scrollAnchorHeight = baselineAnchorTop;
    view.requestMeasure({ read: () => true });

    internals.measure(true);

    return {
      finalTop: currentTop,
      scrollByCalls,
      directScrollTopWrites,
    };
  }

  it("preserves intervening native scroll travel when content above the anchor grows (positive diff)", () => {
    const result = runAnchorCorrection({
      initialTop: 300,
      initialFirstLineHeight: 20,
      nextFirstLineHeight: 68,
      interveningNativeDelta: 35,
    });

    expect(result.scrollByCalls).toEqual([[0, 48]]);
    expect(result.directScrollTopWrites).toEqual([]);
    expect(result.finalTop).toBe(300 + 35 + 48);
  });

  it("preserves intervening native scroll travel when content above the anchor shrinks (negative diff)", () => {
    const result = runAnchorCorrection({
      initialTop: 300,
      initialFirstLineHeight: 68,
      nextFirstLineHeight: 36,
      interveningNativeDelta: -20,
    });

    expect(result.scrollByCalls).toEqual([[0, -32]]);
    expect(result.directScrollTopWrites).toEqual([]);
    expect(result.finalTop).toBe(300 - 20 - 32);
  });

  it("issues no scrollBy correction when anchor height is unchanged (stationary control)", () => {
    const result = runAnchorCorrection({
      initialTop: 300,
      initialFirstLineHeight: 20,
      nextFirstLineHeight: 20,
      interveningNativeDelta: 0,
    });

    expect(result.scrollByCalls).toEqual([]);
    expect(result.directScrollTopWrites).toEqual([]);
    expect(result.finalTop).toBe(300);
  });
});
