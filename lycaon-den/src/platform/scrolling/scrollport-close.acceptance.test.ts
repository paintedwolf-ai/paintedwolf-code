// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { animateHeightToggle } from "../../ui/height-toggle-motion.ts";
import {
  createScrollportFixture,
  extentHoldPx,
  stubAnimationFrames,
  unbindTrackedScrollportMotion,
} from "./scrollport-motion-test-harness.ts";
import { unbindScrollportMotion } from "./scrollport-motion.ts";
import type { ScrollportCommitSource } from "./scrollport-motion-types.ts";

afterEach(() => {
  unbindTrackedScrollportMotion();
  document.body.replaceChildren();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

type CommitRecord = {
  frame: number;
  source: ScrollportCommitSource;
  top: number;
};

function setupCloseScene(opts: {
  clientHeight?: number;
  initialScrollHeight: number;
  initialScrollTop: number;
  tailPinned?: boolean;
  headerDocumentTop: () => number;
}) {
  const fixture = createScrollportFixture({
    clientHeight: opts.clientHeight ?? 600,
    initialScrollHeight: opts.initialScrollHeight,
    initialScrollTop: opts.initialScrollTop,
  });
  if (opts.tailPinned !== undefined) {
    fixture.motion.tail.setTailPin(() => opts.tailPinned!);
  }
  const shell = document.createElement("details");
  const press = document.createElement("summary");
  shell.appendChild(press);
  fixture.viewport.querySelector("section")!.prepend(shell);
  document.body.append(fixture.host);

  const rect = () => ({ top: opts.headerDocumentTop() - fixture.viewport.scrollTop, height: 0 }) as DOMRect;
  shell.getBoundingClientRect = rect;
  press.getBoundingClientRect = rect;

  let currentFrame = 0;
  const commits: CommitRecord[] = [];
  fixture.motion.subscribeCommits((source, position) => {
    commits.push({ frame: currentFrame, source, top: position.top });
  });

  return {
    fixture,
    shell,
    press,
    commits,
    setFrame(n: number) {
      currentFrame = n;
    },
    clickHeader() {
      press.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 1 }));
    },
    headerViewportTop() {
      return opts.headerDocumentTop() - fixture.viewport.scrollTop;
    },
    writesInFrame(n: number) {
      return commits.filter((c) => c.frame === n).length;
    },
    writesAfterFrame(n: number) {
      return commits.filter((c) => c.frame > n);
    },
  };
}

describe("disclosure close and open scrollport motion", () => {
  it("close at the tail follows the painted tail in one motion with zero writes after the last frame", () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
    const frames = stubAnimationFrames();
    const scene = setupCloseScene({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 1400,
      tailPinned: true,
      headerDocumentTop: () => 1500,
    });
    const { fixture, shell } = scene;

    scene.clickHeader();
    const change = fixture.motion.declareHeightChange(shell, "close");

    const heights = [1940, 1860, 1780, 1720, 1700];
    const offsets: number[] = [];
    for (let i = 0; i < heights.length; i += 1) {
      const frame = i + 1;
      scene.setFrame(frame);
      const height = heights[i]!;
      fixture.setNaturalScrollHeight(height);
      fixture.motion.notifyLayoutMutated();
      frames.flush(4, frame * 16);
      offsets.push(fixture.viewport.scrollTop);
      expect(fixture.viewport.scrollTop).toBe(height - 600);
      expect(extentHoldPx(fixture.viewport)).toBe(0);
      expect(scene.writesInFrame(frame)).toBeLessThanOrEqual(1);
    }

    change.end();
    const lastAnimationFrame = heights.length;
    scene.setFrame(lastAnimationFrame + 1);
    frames.flush(4, (lastAnimationFrame + 1) * 16);
    vi.advanceTimersByTime(700);
    scene.setFrame(lastAnimationFrame + 2);
    frames.flush(4, (lastAnimationFrame + 2) * 16);

    expect(offsets).toEqual([1340, 1260, 1180, 1120, 1100]);
    expect(fixture.viewport.scrollTop).toBe(1100);
    expect(fixture.motion.extent.tailOffsetY()).toBe(1100);
    expect(extentHoldPx(fixture.viewport)).toBe(0);
    expect(scene.writesAfterFrame(lastAnimationFrame)).toEqual([]);
    unbindScrollportMotion(fixture.host);
  });

  it("close at one contraction short of the tail keeps the header still until the tail reaches the viewport bottom, then follows the tail", () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
    const frames = stubAnimationFrames();
    const scene = setupCloseScene({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 1250,
      tailPinned: false,
      headerDocumentTop: () => 1500,
    });
    const { fixture, shell } = scene;
    const initialHeaderTop = scene.headerViewportTop();
    expect(initialHeaderTop).toBe(250);

    scene.clickHeader();
    const change = fixture.motion.declareHeightChange(shell, "close");

    // Tails: 1350, 1250 (within range -> header stays still), then 1180, 1120, 1100 (past tail -> view follows tail).
    const heights = [1950, 1850, 1780, 1720, 1700];
    const offsets: number[] = [];
    const headerTops: number[] = [];
    for (let i = 0; i < heights.length; i += 1) {
      const frame = i + 1;
      scene.setFrame(frame);
      const height = heights[i]!;
      fixture.setNaturalScrollHeight(height);
      fixture.motion.notifyLayoutMutated();
      frames.flush(4, frame * 16);
      offsets.push(fixture.viewport.scrollTop);
      headerTops.push(scene.headerViewportTop());
      expect(extentHoldPx(fixture.viewport)).toBe(0);
      expect(scene.writesInFrame(frame)).toBeLessThanOrEqual(1);
    }

    change.end();
    const lastAnimationFrame = heights.length;
    scene.setFrame(lastAnimationFrame + 1);
    frames.flush(4, (lastAnimationFrame + 1) * 16);
    vi.advanceTimersByTime(700);
    scene.setFrame(lastAnimationFrame + 2);
    frames.flush(4, (lastAnimationFrame + 2) * 16);

    expect(offsets).toEqual([1250, 1250, 1180, 1120, 1100]);
    expect(headerTops.slice(0, 2)).toEqual([250, 250]);
    expect(fixture.viewport.scrollTop).toBe(1100);
    expect(fixture.motion.extent.tailOffsetY()).toBe(1100);
    expect(extentHoldPx(fixture.viewport)).toBe(0);
    expect(scene.writesAfterFrame(lastAnimationFrame)).toEqual([]);
    unbindScrollportMotion(fixture.host);
  });

  it("close mid-history keeps the clicked header under the pointer with no writes after the last frame", () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
    const frames = stubAnimationFrames();
    const scene = setupCloseScene({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 400,
      tailPinned: false,
      headerDocumentTop: () => 550,
    });
    const { fixture, shell } = scene;
    const initialHeaderTop = scene.headerViewportTop();
    expect(initialHeaderTop).toBe(150);

    scene.clickHeader();
    const change = fixture.motion.declareHeightChange(shell, "close");

    const heights = [1940, 1860, 1780, 1720, 1700];
    for (let i = 0; i < heights.length; i += 1) {
      const frame = i + 1;
      scene.setFrame(frame);
      fixture.setNaturalScrollHeight(heights[i]!);
      fixture.motion.notifyLayoutMutated();
      frames.flush(4, frame * 16);
      expect(fixture.viewport.scrollTop).toBe(400);
      expect(scene.headerViewportTop()).toBe(initialHeaderTop);
      expect(extentHoldPx(fixture.viewport)).toBe(0);
      expect(scene.writesInFrame(frame)).toBeLessThanOrEqual(1);
    }

    change.end();
    const lastAnimationFrame = heights.length;
    scene.setFrame(lastAnimationFrame + 1);
    frames.flush(4, (lastAnimationFrame + 1) * 16);
    vi.advanceTimersByTime(700);
    scene.setFrame(lastAnimationFrame + 2);
    frames.flush(4, (lastAnimationFrame + 2) * 16);

    expect(fixture.viewport.scrollTop).toBe(400);
    expect(scene.headerViewportTop()).toBe(initialHeaderTop);
    expect(scene.writesAfterFrame(lastAnimationFrame)).toEqual([]);
    unbindScrollportMotion(fixture.host);
  });

  it("reduced motion close at the tail and mid-history takes the same path with no animation", async () => {
    const frames = stubAnimationFrames();
    vi.stubGlobal("matchMedia", () => ({ matches: true }));

    // 1. At the tail
    const atTail = setupCloseScene({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 1400,
      tailPinned: true,
      headerDocumentTop: () => 1500,
    });
    const tailAnimate = vi.fn();
    atTail.shell.animate = tailAnimate as unknown as HTMLElement["animate"];
    atTail.clickHeader();
    atTail.setFrame(1);
    animateHeightToggle(atTail.shell, {
      direction: "close",
      showBody: () => {},
      hideBody: () => {},
      closeBody: () => {
        atTail.fixture.setNaturalScrollHeight(1700);
        atTail.fixture.motion.notifyLayoutMutated();
      },
      resetBodyVisibility: () => {},
      collapsedHeight: () => 40,
      bodyStillOpen: () => false,
    });
    await Promise.resolve();
    atTail.setFrame(2);
    frames.flush(4, 32);

    expect(tailAnimate).not.toHaveBeenCalled();
    expect(atTail.fixture.viewport.scrollTop).toBe(1100);
    expect(extentHoldPx(atTail.fixture.viewport)).toBe(0);
    expect(atTail.writesAfterFrame(1)).toEqual([]);
    unbindScrollportMotion(atTail.fixture.host);

    // 2. Mid-history
    const midHistory = setupCloseScene({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 400,
      tailPinned: false,
      headerDocumentTop: () => 550,
    });
    const midAnimate = vi.fn();
    midHistory.shell.animate = midAnimate as unknown as HTMLElement["animate"];
    midHistory.clickHeader();
    midHistory.setFrame(1);
    animateHeightToggle(midHistory.shell, {
      direction: "close",
      showBody: () => {},
      hideBody: () => {},
      closeBody: () => {
        midHistory.fixture.setNaturalScrollHeight(1700);
        midHistory.fixture.motion.notifyLayoutMutated();
      },
      resetBodyVisibility: () => {},
      collapsedHeight: () => 40,
      bodyStillOpen: () => false,
    });
    await Promise.resolve();
    midHistory.setFrame(2);
    frames.flush(4, 32);

    expect(midAnimate).not.toHaveBeenCalled();
    expect(midHistory.fixture.viewport.scrollTop).toBe(400);
    expect(midHistory.headerViewportTop()).toBe(150);
    expect(extentHoldPx(midHistory.fixture.viewport)).toBe(0);
    expect(midHistory.writesAfterFrame(1)).toEqual([]);
    unbindScrollportMotion(midHistory.fixture.host);
  });

  it("known limit: one frame of growth during a close at the tail moves the pinned view for that frame and finishes on the painted tail", () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
    const frames = stubAnimationFrames();
    const scene = setupCloseScene({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 1400,
      tailPinned: true,
      headerDocumentTop: () => 1500,
    });
    const { fixture, shell } = scene;

    scene.clickHeader();
    const change = fixture.motion.declareHeightChange(shell, "close");

    // Frame 3 injects a +69 px one-frame growth transient on top of 1860 -> 1929.
    const heights = [1940, 1860, 1929, 1760, 1700];
    const offsets: number[] = [];
    for (let i = 0; i < heights.length; i += 1) {
      const frame = i + 1;
      scene.setFrame(frame);
      fixture.setNaturalScrollHeight(heights[i]!);
      fixture.motion.notifyLayoutMutated();
      frames.flush(4, frame * 16);
      offsets.push(fixture.viewport.scrollTop);
      expect(extentHoldPx(fixture.viewport)).toBe(0);
    }

    change.end();
    const lastAnimationFrame = heights.length;
    scene.setFrame(lastAnimationFrame + 1);
    frames.flush(4, (lastAnimationFrame + 1) * 16);
    vi.advanceTimersByTime(700);
    scene.setFrame(lastAnimationFrame + 2);
    frames.flush(4, (lastAnimationFrame + 2) * 16);

    // Stated offsets: tail pin follows the +69 px growth frame (1260 -> 1329), then native clamp
    // carries the remaining close frames directly to the painted tail (1160 -> 1100).
    expect(offsets).toEqual([1340, 1260, 1329, 1160, 1100]);
    expect(scene.commits).toEqual([{ frame: 3, source: "repin_tail", top: 1329 }]);
    expect(fixture.viewport.scrollTop).toBe(1100);
    expect(extentHoldPx(fixture.viewport)).toBe(0);
    expect(scene.writesAfterFrame(lastAnimationFrame)).toEqual([]);
    unbindScrollportMotion(fixture.host);
  });

  it("open at the tail with tail pin active keeps the clicked header at the same viewport position on every frame", () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
    const frames = stubAnimationFrames();
    const scene = setupCloseScene({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 1400,
      tailPinned: true,
      headerDocumentTop: () => 1500,
    });
    const { fixture, shell } = scene;
    const initialHeaderTop = scene.headerViewportTop();
    expect(initialHeaderTop).toBe(100);

    scene.clickHeader();
    const change = fixture.motion.declareHeightChange(shell, "open");

    const heights = [2060, 2140, 2220, 2280, 2300];
    for (let i = 0; i < heights.length; i += 1) {
      const frame = i + 1;
      scene.setFrame(frame);
      fixture.setNaturalScrollHeight(heights[i]!);
      fixture.motion.notifyLayoutMutated();
      frames.flush(4, frame * 16);
      expect(fixture.viewport.scrollTop).toBe(1400);
      expect(scene.headerViewportTop()).toBe(initialHeaderTop);
      expect(extentHoldPx(fixture.viewport)).toBe(0);
    }

    change.end();
    unbindScrollportMotion(fixture.host);
  });

  it("open mid-history keeps the clicked header at the same viewport position on every frame", () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
    const frames = stubAnimationFrames();
    const scene = setupCloseScene({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 400,
      tailPinned: false,
      headerDocumentTop: () => 550,
    });
    const { fixture, shell } = scene;
    const initialHeaderTop = scene.headerViewportTop();
    expect(initialHeaderTop).toBe(150);

    scene.clickHeader();
    const change = fixture.motion.declareHeightChange(shell, "open");

    const heights = [2060, 2140, 2220, 2280, 2300];
    for (let i = 0; i < heights.length; i += 1) {
      const frame = i + 1;
      scene.setFrame(frame);
      fixture.setNaturalScrollHeight(heights[i]!);
      fixture.motion.notifyLayoutMutated();
      frames.flush(4, frame * 16);
      expect(fixture.viewport.scrollTop).toBe(400);
      expect(scene.headerViewportTop()).toBe(initialHeaderTop);
      expect(extentHoldPx(fixture.viewport)).toBe(0);
    }

    change.end();
    const lastAnimationFrame = heights.length;
    scene.setFrame(lastAnimationFrame + 1);
    frames.flush(4, (lastAnimationFrame + 1) * 16);
    expect(fixture.viewport.scrollTop).toBe(400);
    expect(scene.headerViewportTop()).toBe(initialHeaderTop);
    expect(scene.writesAfterFrame(lastAnimationFrame)).toEqual([]);
    unbindScrollportMotion(fixture.host);
  });
});
