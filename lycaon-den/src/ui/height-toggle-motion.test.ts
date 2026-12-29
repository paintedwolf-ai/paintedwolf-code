// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import type { SharedResizeListener } from "../layout/shared-resize-observer.ts";

const sharedBoxes = vi.hoisted(() => new Map<Element, SharedResizeListener>());
vi.mock("../layout/shared-resize-observer.ts", () => ({
  observeSharedContentBox: (el: Element, listener: SharedResizeListener) => {
    sharedBoxes.set(el, listener);
    return () => sharedBoxes.delete(el);
  },
}));
import {
  HEIGHT_TOGGLE_TIMING,
  animateHeightToggle,
  heightToggleTargetFor,
  isHeightToggleAnimating,
  followBodyHeight,
  type HeightMotionTiming,
} from "./height-toggle-motion.ts";
import {
  createScrollportFixture,
  unbindTrackedScrollportMotion,
} from "../platform/scrolling/scrollport-motion-test-harness.ts";

function nextFrame(): Promise<void> {
  return new Promise((resolve) => requestAnimationFrame(() => resolve()));
}

function animationDouble(shell: HTMLElement) {
  let latest: Animation | undefined;
  shell.animate = vi.fn(() => {
    latest = {
      cancel: vi.fn(),
      onfinish: null,
    } as unknown as Animation;
    return latest;
  });
  return {
    finish: () => {
      const animation = latest;
      if (!animation) throw new Error("height toggle did not start");
      animation.onfinish?.call(
        animation,
        new Event("finish") as AnimationPlaybackEvent,
      );
    },
    cancel: () => {
      const animation = latest;
      if (!animation) throw new Error("height toggle did not start");
      animation.oncancel?.call(
        animation,
        new Event("cancel") as AnimationPlaybackEvent,
      );
    },
  };
}

function surface() {
  document.head.innerHTML = `
    <style>
      .motion-surface { border-radius: 8px; }
    </style>
  `;
  const shell = document.createElement("div");
  shell.className = "motion-surface";
  Object.defineProperty(shell, "scrollHeight", { value: 180 });
  shell.getBoundingClientRect = () => ({ height: 28 }) as DOMRect;
  document.body.append(shell);
  return shell;
}

function roundedClipPath(): string {
  const style = document.createElement("div").style;
  style.clipPath = "inset(0 round 8px)";
  expect(style.clipPath).not.toBe("");
  return style.clipPath;
}

afterEach(() => {
  document.head.replaceChildren();
  document.body.replaceChildren();
  vi.restoreAllMocks();
});

describe("height toggle motion", () => {
  it("locks the existing CSS corner for the full opening motion", async () => {
    const shell = surface();
    const animation = animationDouble(shell);

    animateHeightToggle(shell, {
      direction: "open",
      showBody: () => shell.setAttribute("data-open", ""),
      hideBody: () => {},
      closeBody: () => {},
      resetBodyVisibility: () => {},
      collapsedHeight: () => 28,
      bodyStillOpen: () => shell.hasAttribute("data-open"),
    });

    expect(shell.style.borderRadius).toBe("8px");
    expect(shell.style.clipPath).toBe(roundedClipPath());
    expect(shell.style.overflow).toBe("hidden");
    expect(shell.hasAttribute("data-animating")).toBe(true);

    animation.finish();
    expect(shell.style.clipPath).toBe(roundedClipPath());
    await nextFrame();

    expect(shell.style.borderRadius).toBe("");
    expect(shell.style.clipPath).toBe("");
    expect(getComputedStyle(shell).borderRadius).toBe("8px");
    expect(shell.hasAttribute("data-animating")).toBe(false);
  });

  it("stops and releases lock when a closing card is detached while bodyStillOpen stays true", async () => {
    const shell = surface();
    shell.setAttribute("data-open", "");
    const animation = animationDouble(shell);
    const onSettled = vi.fn();
    const rafSpy = vi.spyOn(globalThis, "requestAnimationFrame");

    animateHeightToggle(shell, {
      direction: "close",
      showBody: () => {},
      hideBody: () => {},
      closeBody: () => {},
      resetBodyVisibility: () => {},
      collapsedHeight: () => 28,
      bodyStillOpen: () => true,
      onSettled,
    });

    shell.remove();
    animation.finish();
    await nextFrame();
    const callsAfterFirstFrame = rafSpy.mock.calls.length;
    await nextFrame();

    expect(isHeightToggleAnimating(shell)).toBe(false);
    expect(shell.hasAttribute("data-animating")).toBe(false);
    expect(shell.hasAttribute("data-closing")).toBe(false);
    expect(onSettled).toHaveBeenCalledOnce();
    expect(rafSpy.mock.calls.length).toBe(callsAfterFirstFrame + 1);
  });

  it("keeps the same corner through closing and cleanup", async () => {
    const shell = surface();
    shell.setAttribute("data-open", "");
    const animation = animationDouble(shell);

    animateHeightToggle(shell, {
      direction: "close",
      showBody: () => {},
      hideBody: () => {},
      closeBody: () => shell.removeAttribute("data-open"),
      resetBodyVisibility: () => {},
      collapsedHeight: () => 28,
      bodyStillOpen: () => shell.hasAttribute("data-open"),
    });

    animation.finish();
    expect(getComputedStyle(shell).borderRadius).toBe("8px");
    expect(shell.style.clipPath).toBe(roundedClipPath());
    await nextFrame();

    expect(shell.style.clipPath).toBe("");
    expect(getComputedStyle(shell).borderRadius).toBe("8px");
  });

  it("releases the layout lock when the browser cancels an animation", () => {
    const shell = surface();
    const animation = animationDouble(shell);
    const settled = vi.fn();

    animateHeightToggle(shell, {
      direction: "open",
      showBody: () => shell.setAttribute("data-open", ""),
      hideBody: () => {},
      closeBody: () => {},
      resetBodyVisibility: () => {},
      collapsedHeight: () => 28,
      bodyStillOpen: () => shell.hasAttribute("data-open"),
      onSettled: settled,
    });

    animation.cancel();

    expect(shell.style.height).toBe("");
    expect(shell.style.overflow).toBe("");
    expect(shell.hasAttribute("data-animating")).toBe(false);
    expect(settled).toHaveBeenCalledOnce();
  });

  it("lands at once without motion and settles after reactive bodies mount", async () => {
    const shell = surface();
    const settled = vi.fn();
    const steps: string[] = [];

    animateHeightToggle(shell, {
      direction: "close",
      showBody: () => steps.push("show"),
      hideBody: () => steps.push("hide"),
      closeBody: () => steps.push("close"),
      resetBodyVisibility: () => steps.push("reset"),
      collapsedHeight: () => 28,
      bodyStillOpen: () => false,
      onSettled: settled,
    });

    expect(steps).toEqual(["hide", "close", "reset"]);
    expect(shell.style.height).toBe("");
    expect(settled).not.toHaveBeenCalled();
    await Promise.resolve();
    expect(settled).toHaveBeenCalledOnce();
  });

  it("reports target state during height toggle animation", async () => {
    const shell = surface();
    expect(heightToggleTargetFor(shell)).toBeUndefined();

    let open = true;
    const animation = animationDouble(shell);
    animateHeightToggle(shell, {
      direction: "close",
      showBody: () => {},
      hideBody: () => {},
      closeBody: () => {
        open = false;
      },
      resetBodyVisibility: () => {},
      collapsedHeight: () => 28,
      bodyStillOpen: () => open,
    });

    expect(heightToggleTargetFor(shell)).toBe(false);

    animation.finish();
    await nextFrame();
    expect(heightToggleTargetFor(shell)).toBeUndefined();
  });
});

const DRAFT: HeightMotionTiming = { duration: 120, easing: "cubic-bezier(0.2, 0, 0, 1)" };

type AnimationStub = Animation & { keyframes: unknown; timing: KeyframeAnimationOptions };

function followSurface(initial: { shell: number; body: number }) {
  const shell = document.createElement("div");
  const body = document.createElement("div");
  shell.style.borderTop = "1px solid";
  shell.style.borderBottom = "1px solid";
  shell.append(body);
  document.body.append(shell);
  const heights = { ...initial };
  shell.getBoundingClientRect = () => ({ height: heights.shell }) as DOMRect;
  body.getBoundingClientRect = () => ({ height: heights.body, width: 400 }) as DOMRect;
  const animations: AnimationStub[] = [];
  shell.animate = vi.fn((keyframes, timing) => {
    const animation = {
      keyframes,
      timing,
      cancel: vi.fn(),
      onfinish: null,
      oncancel: null,
    } as unknown as AnimationStub;
    animations.push(animation);
    return animation;
  });
  return { shell, body, heights, animations };
}

function finish(animation: Animation) {
  animation.onfinish?.call(animation, new Event("finish") as AnimationPlaybackEvent);
}

describe("followed body height", () => {
  it("holds sibling geometry through the frame that measures and installs the animation", async () => {
    const { shell, body, heights } = followSurface({ shell: 62, body: 60 });
    const follow = followBodyHeight(shell, body);
    const locked = () => {
      expect(shell.style.minHeight).toBe("62px");
      expect(shell.style.maxHeight).toBe("62px");
    };
    const measure = body.getBoundingClientRect;
    body.getBoundingClientRect = () => { locked(); return measure.call(body); };
    const animate = shell.animate;
    shell.animate = (...args) => { locked(); return animate.apply(shell, args); };
    follow.change(DRAFT, () => { locked(); heights.body = 120; });
    // The pin holds until the frame has measured the body.
    locked();
    await nextFrame();
    expect(shell.style.minHeight).toBe("");
    expect(shell.style.maxHeight).toBe("");
    expect(() => follow.change(DRAFT, () => {
      throw new Error("mutation failed");
    })).toThrow("mutation failed");
    expect(shell.style.minHeight).toBe("");
    expect(shell.style.maxHeight).toBe("");
    follow.dispose();
  });

  it("eases from the rendered height to the body measured in the next frame", async () => {
    const { shell, body, heights, animations } = followSurface({ shell: 62, body: 60 });
    const follow = followBodyHeight(shell, body);
    const measure = vi.spyOn(body, "getBoundingClientRect");
    let lockedDuringMutation = "";

    follow.change(DRAFT, () => {
      lockedDuringMutation = shell.style.minHeight;
      heights.body = 80;
    });

    expect(lockedDuringMutation).toBe("62px");
    // The mutation's own frame lays the body out once for every change.
    expect(measure).not.toHaveBeenCalled();
    await nextFrame();
    expect(measure).toHaveBeenCalledOnce();
    expect(shell.style.minHeight).toBe("");
    expect(animations).toHaveLength(1);
    expect(animations[0]!.keyframes).toEqual({ height: ["62px", "82px"] });
    expect(animations[0]!.timing).toEqual(DRAFT);
    expect(shell.style.overflow).toBe("clip");

    finish(animations[0]!);
    expect(shell.style.overflow).toBe("");
    follow.dispose();
  });

  it("measures once for every change in a frame and moves on the longer motion", async () => {
    const { shell, body, heights, animations } = followSurface({ shell: 62, body: 60 });
    const follow = followBodyHeight(shell, body);
    const from = vi.spyOn(shell, "getBoundingClientRect");
    const measure = vi.spyOn(body, "getBoundingClientRect");

    // A send clears the draft and mounts the activity line in one frame.
    follow.change(DRAFT, () => { heights.body = 40; });
    follow.change(HEIGHT_TOGGLE_TIMING, () => { heights.body = 64; });
    expect(from).toHaveBeenCalledOnce();
    await nextFrame();

    expect(measure).toHaveBeenCalledOnce();
    expect(animations).toHaveLength(1);
    expect(animations[0]!.keyframes).toEqual({ height: ["62px", "66px"] });
    expect(animations[0]!.timing).toEqual(HEIGHT_TOGGLE_TIMING);
    follow.dispose();
  });

  it("skips measurement when a keystroke keeps the draft's height", async () => {
    const { shell, body, animations } = followSurface({ shell: 62, body: 60 });
    const follow = followBodyHeight(shell, body);
    const measure = vi.spyOn(body, "getBoundingClientRect");

    follow.change(DRAFT, () => false);
    await nextFrame();

    expect(measure).not.toHaveBeenCalled();
    expect(animations).toHaveLength(0);
    expect(shell.style.minHeight).toBe("");
    follow.dispose();
  });

  it("keeps a running curve when the destination is unchanged", async () => {
    const { shell, body, heights, animations } = followSurface({ shell: 62, body: 60 });
    const follow = followBodyHeight(shell, body);

    follow.change(DRAFT, () => {
      heights.body = 80;
    });
    await nextFrame();
    heights.shell = 70;
    follow.change(DRAFT, () => {});
    await nextFrame();

    expect(animations).toHaveLength(1);
    expect(animations[0]!.cancel).not.toHaveBeenCalled();
    follow.dispose();
  });

  it("retargets from the current height when the destination moves", async () => {
    const { shell, body, heights, animations } = followSurface({ shell: 62, body: 60 });
    const follow = followBodyHeight(shell, body);

    follow.change(DRAFT, () => {
      heights.body = 80;
    });
    await nextFrame();
    heights.shell = 70;
    follow.change(DRAFT, () => {
      heights.body = 100;
    });
    await nextFrame();

    expect(animations).toHaveLength(2);
    expect(animations[0]!.cancel).toHaveBeenCalledOnce();
    expect(animations[1]!.keyframes).toEqual({ height: ["70px", "102px"] });

    // The superseded curve cannot release the clip the new one holds.
    finish(animations[0]!);
    expect(shell.style.overflow).toBe("clip");
    finish(animations[1]!);
    expect(shell.style.overflow).toBe("");
    follow.dispose();
  });

  it("retargets a running motion when the body changes underneath it", async () => {
    const { shell, body, heights, animations } = followSurface({ shell: 62, body: 60 });
    const follow = followBodyHeight(shell, body);

    follow.change(DRAFT, () => {
      heights.body = 80;
    });
    await nextFrame();
    heights.shell = 70;
    // An attachment chip mounts mid-motion.
    sharedBoxes.get(body)?.({ width: 400, height: 102, borderWidth: 400, borderHeight: 102 });

    expect(animations).toHaveLength(2);
    expect(animations[1]!.keyframes).toEqual({ height: ["70px", "104px"] });
    expect(animations[1]!.timing).toEqual(DRAFT);
    follow.dispose();
  });

  it("ignores body changes while no motion runs", () => {
    const { shell, body, animations } = followSurface({ shell: 62, body: 60 });
    const follow = followBodyHeight(shell, body);

    sharedBoxes.get(body)?.({ width: 400, height: 90, borderWidth: 400, borderHeight: 90 });

    expect(animations).toHaveLength(0);
    follow.dispose();
    expect(sharedBoxes.has(body)).toBe(false);
  });

  it("lands without motion for snaps, hidden shells, and reduced motion", async () => {
    const { shell, body, heights, animations } = followSurface({ shell: 62, body: 60 });
    const follow = followBodyHeight(shell, body);
    const measure = vi.spyOn(body, "getBoundingClientRect");

    follow.snap(() => {
      heights.body = 90;
    });
    // Chrome that mounts in the same frame as a snap lands with it.
    follow.change(HEIGHT_TOGGLE_TIMING, () => {
      heights.body = 110;
    });
    expect(shell.style.minHeight).toBe("");
    await nextFrame();
    expect(measure).not.toHaveBeenCalled();
    expect(animations).toHaveLength(0);

    heights.shell = 0;
    follow.change(DRAFT, () => {
      heights.body = 120;
    });
    await nextFrame();
    expect(animations).toHaveLength(0);

    heights.shell = 122;
    const matchMedia = window.matchMedia;
    window.matchMedia = vi.fn(() => ({ matches: true }) as MediaQueryList);
    try {
      follow.change(DRAFT, () => {
        heights.body = 40;
      });
      await nextFrame();
    } finally {
      window.matchMedia = matchMedia;
    }
    expect(animations).toHaveLength(0);
    expect(shell.style.overflow).toBe("");
    follow.dispose();
  });

  it("releases a running motion and a pending measurement on dispose", async () => {
    const { shell, body, heights, animations } = followSurface({ shell: 62, body: 60 });
    const follow = followBodyHeight(shell, body);

    follow.change(DRAFT, () => {
      heights.body = 80;
    });
    await nextFrame();
    follow.change(DRAFT, () => {
      heights.body = 90;
    });
    follow.dispose();
    await nextFrame();

    expect(animations).toHaveLength(1);
    expect(animations[0]!.cancel).toHaveBeenCalledOnce();
    expect(shell.style.overflow).toBe("");
    expect(shell.style.minHeight).toBe("");
  });

  it("batches all click-time layout reads before style mutations for open and close toggles", async () => {
    const fixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 1600,
      initialScrollTop: 400,
    });
    document.body.append(fixture.host);

    const shell = document.createElement("div");
    const header = document.createElement("button");
    const body = document.createElement("div");
    shell.append(header, body);
    fixture.viewport.querySelector("section")!.append(shell);

    const ops: Array<"read" | "write"> = [];
    const recordRead = <T,>(value: T): T => {
      ops.push("read");
      return value;
    };

    shell.getBoundingClientRect = () => recordRead(new DOMRect(0, 120, 400, 180));
    header.getBoundingClientRect = () => recordRead(new DOMRect(0, 120, 400, 36));
    fixture.viewport.getBoundingClientRect = () => recordRead(new DOMRect(0, 0, 600, 600));
    Object.defineProperty(shell, "scrollHeight", {
      configurable: true,
      get: () => recordRead(180),
    });

    const originalGetComputedStyle = window.getComputedStyle.bind(window);
    const computedSpy = vi.spyOn(window, "getComputedStyle").mockImplementation((el, pseudo) => {
      if (el === shell) ops.push("read");
      return originalGetComputedStyle(el, pseudo);
    });

    const styleDescriptor = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "style")!;
    const rawStyle = shell.style;
    const trackedStyle = new Proxy(rawStyle, {
      set(target, prop, value) {
        ops.push("write");
        return Reflect.set(target, prop, value);
      },
      get(target, prop) {
        const value = Reflect.get(target, prop);
        if (prop === "removeProperty" && typeof value === "function") {
          return (...args: unknown[]) => {
            ops.push("write");
            return value.apply(target, args);
          };
        }
        return typeof value === "function" ? value.bind(target) : value;
      },
    });
    Object.defineProperty(shell, "style", {
      configurable: true,
      get: () => trackedStyle,
    });

    const motion = animationDouble(shell);
    const originalAnimate = shell.animate;
    shell.animate = ((...args: Parameters<HTMLElement["animate"]>) => {
      ops.push("write");
      return originalAnimate.apply(shell, args);
    }) as HTMLElement["animate"];

    const countInterleavedReadAfterWrite = (sequence: readonly ("read" | "write")[]) => {
      let seenWrite = false;
      let forcedLayouts = 0;
      for (const op of sequence) {
        if (op === "write") seenWrite = true;
        else if (seenWrite) forcedLayouts += 1;
      }
      return forcedLayouts;
    };

    try {
      // Close click: all reads (shell height, radius, header height, press-anchor rects)
      // happen before any style/animation write.
      ops.length = 0;
      header.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 1 }));
      animateHeightToggle(shell, {
        direction: "close",
        showBody: () => {},
        hideBody: () => {},
        closeBody: () => {},
        resetBodyVisibility: () => {},
        collapsedHeight: () => header.getBoundingClientRect().height,
        bodyStillOpen: () => false,
      });
      expect(ops.includes("read")).toBe(true);
      expect(ops.includes("write")).toBe(true);
      expect(countInterleavedReadAfterWrite(ops)).toBe(0);

      motion.finish();
      await nextFrame();

      // Open click with deferred body measurement: click turn has 0 read-after-write,
      // and the measurement microtask has 1 measure followed by 1 animate write.
      ops.length = 0;
      header.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 1 }));
      animateHeightToggle(shell, {
        direction: "open",
        deferOpeningMeasurement: true,
        showBody: () => { ops.push("write"); },
        hideBody: () => {},
        closeBody: () => {},
        resetBodyVisibility: () => {},
        collapsedHeight: () => header.getBoundingClientRect().height,
        bodyStillOpen: () => true,
      });
      expect(countInterleavedReadAfterWrite(ops)).toBe(0);

      ops.length = 0;
      await Promise.resolve();
      expect(ops).toEqual(["read", "write"]);
      motion.finish();
      await nextFrame();
    } finally {
      Object.defineProperty(shell, "style", styleDescriptor);
      computedSpy.mockRestore();
      unbindTrackedScrollportMotion();
      fixture.host.remove();
    }
  });
});
