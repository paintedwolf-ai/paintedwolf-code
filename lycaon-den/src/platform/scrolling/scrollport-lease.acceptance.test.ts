// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { resetStreamScrollDebugForTests } from "../../chat/stream/den-scroll-debug.ts";
import { bindScrollportNativeInput, unbindScrollportMotion } from "./scrollport-motion.ts";
import {
  createScrollportFixture,
  extentHoldPx,
  stubAnimationFrames,
  unbindTrackedScrollportMotion,
  wheel,
} from "./scrollport-motion-test-harness.ts";

afterEach(() => {
  unbindTrackedScrollportMotion();
  resetStreamScrollDebugForTests();
  localStorage.removeItem("den:scroll-debug");
  document.body.replaceChildren();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

type TransientSpec = {
  injectAtFrame: number;
  delta: number;
  durationFrames: number;
};

describe("ScrollportMotion range leases and height-transient invariance (I3, I7)", () => {
  describe("close with a transient injected at each frame of the motion", () => {
    function runCloseWithOptionalTransient(opts: {
      initialScrollTop: number;
      tailPinned: boolean;
      transient?: TransientSpec;
    }): number {
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
      const frames = stubAnimationFrames();
      const fixture = createScrollportFixture({
        clientHeight: 600,
        initialScrollHeight: 2000,
        initialScrollTop: opts.initialScrollTop,
      });
      fixture.motion.tail.setTailPin(() => opts.tailPinned);
      const shell = document.createElement("details");
      const press = document.createElement("summary");
      shell.appendChild(press);
      fixture.viewport.querySelector("section")!.prepend(shell);
      document.body.append(fixture.host);
      const rect = () => ({ top: 1500 - fixture.viewport.scrollTop, height: 0 }) as DOMRect;
      shell.getBoundingClientRect = rect;
      press.getBoundingClientRect = rect;

      press.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 1 }));
      const change = fixture.motion.declareHeightChange(shell, "close");

      const baseHeights = [1940, 1860, 1780, 1720, 1700];
      for (let i = 0; i < baseHeights.length; i += 1) {
        const frame = i + 1;
        let height = baseHeights[i]!;
        if (
          opts.transient &&
          frame >= opts.transient.injectAtFrame &&
          frame < opts.transient.injectAtFrame + opts.transient.durationFrames
        ) {
          height += opts.transient.delta;
        }
        fixture.setNaturalScrollHeight(height);
        fixture.motion.notifyLayoutMutated();
        frames.flush(4, frame * 16);
      }

      // Ensure final natural height has returned if the transient extended to the last frame.
      fixture.setNaturalScrollHeight(1700);
      fixture.motion.notifyLayoutMutated();
      frames.flush(4, (baseHeights.length + 1) * 16);

      change.end();
      frames.flush(4, (baseHeights.length + 2) * 16);
      vi.advanceTimersByTime(700);
      frames.flush(4, (baseHeights.length + 3) * 16);

      const finalOffset = fixture.viewport.scrollTop;
      expect(extentHoldPx(fixture.viewport)).toBe(0);
      unbindScrollportMotion(fixture.host);
      fixture.host.remove();
      vi.useRealTimers();
      return finalOffset;
    }

    it.each([
      { label: "at the tail", initialScrollTop: 1400, tailPinned: true, deltas: [69, -69, 180] },
      { label: "one contraction short of the tail", initialScrollTop: 1250, tailPinned: false, deltas: [69, 180] },
      { label: "mid-history", initialScrollTop: 400, tailPinned: false, deltas: [69, -69, 180] },
    ])("ends at the same offset as the baseline for a transient at every frame ($label)", ({ initialScrollTop, tailPinned, deltas }) => {
      const baseline = runCloseWithOptionalTransient({ initialScrollTop, tailPinned });
      for (const delta of deltas) {
        for (const durationFrames of [1, 2]) {
          for (let injectAtFrame = 1; injectAtFrame <= 5; injectAtFrame += 1) {
            const actual = runCloseWithOptionalTransient({
              initialScrollTop,
              tailPinned,
              transient: { injectAtFrame, delta, durationFrames },
            });
            expect(actual, `delta=${delta} dur=${durationFrames} frame=${injectAtFrame}`).toBe(baseline);
          }
        }
      }
    });
  });

  describe("height-transient invariance (I7) for each of the three lease owners", () => {
    it("direct_input: transient at each frame leaves held offset and post-settle offset identical to baseline", async () => {
      async function runDirectInput(transient?: TransientSpec) {
        vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
        const frames = stubAnimationFrames();
        const fixture = createScrollportFixture({
          clientHeight: 600,
          initialScrollHeight: 2000,
          initialScrollTop: 1400,
        });
        document.body.append(fixture.host);

        fixture.motion.input.noteNativeInput("wheel");
        // Content contracts under active direct input so the direct_input lease holds floor 1400.
        const baseHeights = [1880, 1780, 1700, 1700, 1700];
        for (let i = 0; i < baseHeights.length; i += 1) {
          const frame = i + 1;
          let height = baseHeights[i]!;
          if (
            transient &&
            frame >= transient.injectAtFrame &&
            frame < transient.injectAtFrame + transient.durationFrames
          ) {
            height += transient.delta;
          }
          fixture.setNaturalScrollHeight(height);
          fixture.motion.notifyLayoutMutated();
          frames.flush(4, frame * 16);
          // I3: while direct_input lease is live at 1400, reachable range never drops below 1400.
          expect(fixture.viewport.scrollHeight - 600).toBeGreaterThanOrEqual(1400);
        }
        // Return to settled natural height while lease is still active.
        fixture.setNaturalScrollHeight(1700);
        fixture.motion.notifyLayoutMutated();
        frames.flush(4, 100);
        const heldOffset = fixture.viewport.scrollTop;
        expect(extentHoldPx(fixture.viewport)).toBe(300);

        // Let direct input settle; lease hands off to settle glide and settles to the painted tail.
        vi.advanceTimersByTime(700);
        for (let t = 0; t < 40; t += 1) {
          frames.flush(4, 800 + t * 16);
          await Promise.resolve();
          vi.advanceTimersByTime(16);
        }
        const settledOffset = fixture.viewport.scrollTop;
        expect(extentHoldPx(fixture.viewport)).toBe(0);

        unbindScrollportMotion(fixture.host);
        fixture.host.remove();
        vi.useRealTimers();
        return { heldOffset, settledOffset };
      }

      const baseline = await runDirectInput();
      expect(baseline.heldOffset).toBe(1400);
      expect(baseline.settledOffset).toBe(1100);

      for (const delta of [69, 240, -69]) {
        for (const durationFrames of [1, 2]) {
          for (let injectAtFrame = 1; injectAtFrame <= 5; injectAtFrame += 1) {
            const actual = await runDirectInput({ injectAtFrame, delta, durationFrames });
            expect(actual, `direct_input delta=${delta} dur=${durationFrames} f=${injectAtFrame}`).toEqual(baseline);
          }
        }
      }
    });

    it("pending_correction: transient at each frame leaves landed offset identical to baseline", () => {
      function runPendingCorrection(transient?: TransientSpec) {
        vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
        const frames = stubAnimationFrames();
        const fixture = createScrollportFixture({
          clientHeight: 600,
          initialScrollHeight: 2000,
          initialScrollTop: 1300,
        });
        document.body.append(fixture.host);

        // Write targets 1550 ahead of runway geometry (naturalMax = 1400).
        fixture.motion.commit(1550, "layout_compensation");
        expect(extentHoldPx(fixture.viewport)).toBe(150);
        expect(fixture.viewport.scrollTop).toBe(1550);

        // Over 4 frames before runway catches up, inject an optional height transient.
        for (let frame = 1; frame <= 4; frame += 1) {
          let height = 2000;
          if (
            transient &&
            frame >= transient.injectAtFrame &&
            frame < transient.injectAtFrame + transient.durationFrames
          ) {
            height += transient.delta;
          }
          fixture.setNaturalScrollHeight(height);
          fixture.motion.notifyLayoutMutated();
          if (fixture.viewport.scrollTop < 1550) frames.flush(1, frame * 16);
          // I3: pending_correction lease keeps 1550 reachable across any transient.
          expect(fixture.viewport.scrollHeight - 600).toBeGreaterThanOrEqual(1550);
        }

        // Runway finishes at 2000; check offset before release and after repin_tail releases the lease.
        fixture.setNaturalScrollHeight(2000);
        fixture.motion.notifyLayoutMutated();
        if (fixture.viewport.scrollTop < 1550) frames.flush(1, 80);
        const offsetBeforeRelease = fixture.viewport.scrollTop;

        fixture.motion.commit(fixture.motion.extent.tailOffsetY(), "repin_tail");
        expect(extentHoldPx(fixture.viewport)).toBe(0);
        const offsetAfterRelease = fixture.viewport.scrollTop;

        unbindScrollportMotion(fixture.host);
        fixture.host.remove();
        vi.useRealTimers();
        return { offsetBeforeRelease, offsetAfterRelease };
      }

      const baseline = runPendingCorrection();
      expect(baseline.offsetBeforeRelease).toBe(1550);
      expect(baseline.offsetAfterRelease).toBe(1400);

      for (const delta of [69, 250, -69]) {
        for (const durationFrames of [1, 2]) {
          for (let injectAtFrame = 1; injectAtFrame <= 4; injectAtFrame += 1) {
            const actual = runPendingCorrection({ injectAtFrame, delta, durationFrames });
            expect(actual, `pending_correction delta=${delta} dur=${durationFrames} f=${injectAtFrame}`).toEqual(baseline);
          }
        }
      }
    });

    it.each([
      ["absolute", (motion: ReturnType<typeof createScrollportFixture>["motion"]) => motion.commit(1539, "content_shift")],
      ["relative", (motion: ReturnType<typeof createScrollportFixture>["motion"]) => motion.commitShift(-11, 1550, "content_shift")],
    ])("pending_correction: a lower %s correction keeps its offset when its write's reflow lands the contraction, and traces both writes", (_, lower) => {
      stubAnimationFrames();
      localStorage.setItem("den:scroll-debug", "2");
      resetStreamScrollDebugForTests();
      const traced: Array<{ from: number; to: number }> = [];
      vi.spyOn(console, "info").mockImplementation((line: unknown) => {
        const commit = /^\[den:scroll\] commit .*\bfrom=(-?\d+) to=(-?\d+)/.exec(String(line));
        if (commit) traced.push({ from: Number(commit[1]), to: Number(commit[2]) });
      });
      const fixture = createScrollportFixture({
        clientHeight: 600,
        initialScrollHeight: 2000,
        initialScrollTop: 1300,
      });
      document.body.append(fixture.host);
      // Rows above the anchor measured 11 px shorter; layout applies that during the write's reflow.
      let contraction: number | undefined;
      let nativeClamp = false;
      Object.defineProperty(fixture.viewport, "offsetHeight", {
        configurable: true,
        get: () => {
          if (contraction !== undefined) {
            nativeClamp = true;
            fixture.setNaturalScrollHeight(contraction, { notify: false });
            nativeClamp = false;
          }
          contraction = undefined;
          return 600;
        },
      });

      fixture.motion.commit(1550, "content_shift");
      expect(fixture.viewport.scrollTop).toBe(1550);

      const written: typeof traced = [];
      let top = fixture.viewport.scrollTop;
      Object.defineProperty(fixture.viewport, "scrollTop", {
        configurable: true,
        get: () => top,
        set: (to: number) => {
          if (!nativeClamp) written.push({ from: Math.round(top), to });
          top = to;
        },
      });
      traced.length = 0;
      contraction = 1989;
      lower(fixture.motion);
      expect(written).toHaveLength(2);
      expect(traced).toEqual(written);
      expect(fixture.viewport.scrollTop).toBe(1539);
      expect(fixture.viewport.scrollHeight - 600).toBe(1539);
      unbindScrollportMotion(fixture.host);
      fixture.host.remove();
    });

    it("pending_correction: direct commitShift/commit past the tail releases when layout catches up or settles to the tail if it never does", async () => {
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
      const frames = stubAnimationFrames();

      // Case A: runway grows to cover a layout_compensation shift -> lease releases cleanly on reclaim.
      const covered = createScrollportFixture({
        clientHeight: 600,
        initialScrollHeight: 2000,
        initialScrollTop: 1300,
      });
      document.body.append(covered.host);
      covered.motion.commitShift(250, 1300, "layout_compensation");
      expect(covered.viewport.scrollTop).toBe(1550);
      expect(extentHoldPx(covered.viewport)).toBe(150);

      covered.setNaturalScrollHeight(2200);
      covered.motion.notifyLayoutMutated();
      await Promise.resolve();
      frames.flush(4, 16);
      expect(extentHoldPx(covered.viewport)).toBe(0);
      expect(covered.viewport.scrollTop).toBe(1550);
      // Confirm no stale pending_correction lease resurrects a spacer on a later contraction.
      covered.motion.tail.releaseTailRange();
      covered.setNaturalScrollHeight(2000);
      covered.motion.notifyLayoutMutated();
      expect(extentHoldPx(covered.viewport)).toBe(0);
      unbindScrollportMotion(covered.host);
      covered.host.remove();

      // Case B: runway never grows -> reclaim settles to the painted tail and releases the lease.
      const stranded = createScrollportFixture({
        clientHeight: 600,
        initialScrollHeight: 2000,
        initialScrollTop: 1300,
      });
      document.body.append(stranded.host);
      stranded.motion.commit(1550, "layout_compensation");
      expect(stranded.viewport.scrollTop).toBe(1550);
      expect(extentHoldPx(stranded.viewport)).toBe(150);

      await Promise.resolve();
      for (let t = 1; t <= 40; t += 1) {
        frames.flush(2, t * 16);
        await Promise.resolve();
      }
      expect(stranded.viewport.scrollTop).toBe(1400);
      expect(extentHoldPx(stranded.viewport)).toBe(0);
      unbindScrollportMotion(stranded.host);
      stranded.host.remove();
    });

    it("undeclared_contraction: transient at each frame of the hold and settle glide leaves final offset identical to baseline", async () => {
      async function runUndeclaredContraction(transient?: TransientSpec) {
        vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
        const frames = stubAnimationFrames();
        const fixture = createScrollportFixture({
          clientHeight: 600,
          initialScrollHeight: 2000,
          initialScrollTop: 1400,
        });
        document.body.append(fixture.host);

        // Undeclared contraction shrinks natural height from 2000 to 1700 (natural tail 1100).
        fixture.setNaturalScrollHeight(1700);
        fixture.motion.notifyLayoutMutated();
        frames.flush(1, 0);
        expect(fixture.viewport.scrollTop).toBe(1400);
        expect(extentHoldPx(fixture.viewport)).toBe(300);

        for (let frame = 1; frame <= 35; frame += 1) {
          let height = 1700;
          if (
            transient &&
            frame >= transient.injectAtFrame &&
            frame < transient.injectAtFrame + transient.durationFrames
          ) {
            height += transient.delta;
          }
          fixture.setNaturalScrollHeight(height);
          fixture.motion.notifyLayoutMutated();
          frames.flush(1, frame * 16);
          await Promise.resolve();
          if (extentHoldPx(fixture.viewport) > 0) {
            expect(fixture.viewport.scrollHeight - 600).toBeGreaterThanOrEqual(fixture.viewport.scrollTop - 1);
          }
        }

        // Return to settled height and finish any remaining settle frames.
        fixture.setNaturalScrollHeight(1700);
        fixture.motion.notifyLayoutMutated();
        for (let frame = 36; frame <= 80; frame += 1) {
          frames.flush(2, frame * 16);
          await Promise.resolve();
        }

        const finalOffset = fixture.viewport.scrollTop;
        expect(extentHoldPx(fixture.viewport)).toBe(0);

        unbindScrollportMotion(fixture.host);
        fixture.host.remove();
        vi.useRealTimers();
        return finalOffset;
      }

      const baseline = await runUndeclaredContraction();
      expect(baseline).toBe(1100);

      for (const delta of [69, 350, -69]) {
        for (const durationFrames of [1, 2]) {
          for (const injectAtFrame of [1, 2, 4, 8, 15]) {
            const actual = await runUndeclaredContraction({ injectAtFrame, delta, durationFrames });
            expect(actual, `undeclared_contraction delta=${delta} dur=${durationFrames} f=${injectAtFrame}`).toBe(baseline);
          }
        }
      }
    });
  });

  describe("wheel during a close", () => {
    it("direct input wins mid-close and its lease is released when input settles", async () => {
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
      const frames = stubAnimationFrames();
      const fixture = createScrollportFixture({
        clientHeight: 600,
        initialScrollHeight: 2000,
        initialScrollTop: 1400,
      });
      document.body.append(fixture.host);
      const stopInput = bindScrollportNativeInput(fixture.motion);

      const shell = document.createElement("details");
      const press = document.createElement("summary");
      shell.appendChild(press);
      fixture.viewport.querySelector("section")!.prepend(shell);
      const rect = () => ({ top: 1500 - fixture.viewport.scrollTop, height: 0 }) as DOMRect;
      shell.getBoundingClientRect = rect;
      press.getBoundingClientRect = rect;

      // Start a close at the tail.
      press.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 1 }));
      const change = fixture.motion.declareHeightChange(shell, "close");

      // Frame 1: close contracts 2000 -> 1920, following the tail to 1320.
      fixture.setNaturalScrollHeight(1920);
      fixture.motion.notifyLayoutMutated();
      frames.flush(4, 16);
      expect(fixture.viewport.scrollTop).toBe(1320);
      expect(extentHoldPx(fixture.viewport)).toBe(0);

      // Frame 2: reader wheels up to 1280 mid-close -> direct input wins and acquires direct_input lease.
      fixture.viewport.scrollTop = 1280;
      fixture.viewport.dispatchEvent(wheel({ deltaY: -40 }));
      fixture.viewport.dispatchEvent(new Event("scroll"));
      expect(fixture.motion.input.isDirectInputActive()).toBe(true);

      // Frames 3-4: close continues contracting below 1280 (tail 1180, then 1100); direct_input lease holds 1280.
      fixture.setNaturalScrollHeight(1780);
      fixture.motion.notifyLayoutMutated();
      frames.flush(4, 32);
      expect(extentHoldPx(fixture.viewport)).toBe(100);

      fixture.setNaturalScrollHeight(1700);
      fixture.motion.notifyLayoutMutated();
      frames.flush(4, 48);
      expect(extentHoldPx(fixture.viewport)).toBe(180);

      change.end();
      // Once the native wheel stream goes quiet (150ms), direct_input is still active and restores 1280.
      vi.advanceTimersByTime(160);
      frames.flush(4, 224);
      expect(fixture.viewport.scrollTop).toBe(1280);
      expect(extentHoldPx(fixture.viewport)).toBe(180);

      // Once direct input settles, the lease hands off to the settle glide and settles to the painted tail (1100).
      vi.advanceTimersByTime(700);
      for (let t = 0; t < 40; t += 1) {
        frames.flush(4, 800 + t * 16);
        await Promise.resolve();
        vi.advanceTimersByTime(16);
      }
      expect(fixture.motion.input.isDirectInputActive()).toBe(false);
      expect(extentHoldPx(fixture.viewport)).toBe(0);
      expect(fixture.viewport.scrollTop).toBe(1100);

      stopInput();
      unbindScrollportMotion(fixture.host);
    });
  });

  describe("extent-hold trace holders", () => {
    it("reports only live lease owners on extent-hold trace records", () => {
      const frames = stubAnimationFrames();
      resetStreamScrollDebugForTests();
      localStorage.setItem("den:scroll-debug", "2");
      const records: string[] = [];
      vi.spyOn(console, "info").mockImplementation((...args: unknown[]) => {
        const line = String(args[0] ?? "");
        if (line.includes("[den:scroll] extent-hold ")) records.push(line);
      });

      const fixture = createScrollportFixture({
        clientHeight: 600,
        initialScrollHeight: 2000,
        initialScrollTop: 1400,
      });
      document.body.append(fixture.host);

      // 1. pending_correction
      fixture.motion.commit(1500, "layout_compensation");
      fixture.motion.commit(1400, "repin_tail");

      // 2. undeclared_contraction
      fixture.setNaturalScrollHeight(1800);
      fixture.motion.notifyLayoutMutated();
      frames.flush(2, 16);

      // 3. direct_input
      fixture.motion.input.noteNativeInput("wheel");
      fixture.setNaturalScrollHeight(1750);
      fixture.motion.notifyLayoutMutated();
      fixture.motion.dispose();

      expect(records.some((r) => r.includes("holders=pending_correction"))).toBe(true);
      expect(records.some((r) => r.includes("holders=undeclared_contraction"))).toBe(true);
      expect(records.some((r) => r.includes("holders=direct_input"))).toBe(true);
      for (const line of records) {
        expect(line).not.toMatch(/holders=[^ ]*(press|tail_pin|compensation|thumb_drag)/);
      }
    });
  });

  describe("settle glide spacer writes and content-height reads", () => {
    async function measureSettleGlide(kind: "undeclared_contraction" | "direct_input", stepMs: number) {
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
      const frames = stubAnimationFrames();
      const fixture = createScrollportFixture({
        clientHeight: 600,
        initialScrollHeight: 2000,
        initialScrollTop: 1400,
      });
      document.body.append(fixture.host);

      if (kind === "direct_input") {
        fixture.motion.input.noteNativeInput("wheel");
      }
      fixture.setNaturalScrollHeight(1700);
      fixture.motion.notifyLayoutMutated();
      frames.flush(1, performance.now());
      expect(fixture.viewport.scrollTop).toBe(1400);
      expect(extentHoldPx(fixture.viewport)).toBe(300);

      if (kind === "direct_input") {
        // Expire the direct-input settle window so the range hands off to the settle glide.
        vi.advanceTimersByTime(700);
      }

      // Count spacer writes and scrollHeight reads starting once the hold is in place.
      let spacerWrites = 0;
      fixture.motion.extent.subscribeExtent(() => {
        spacerWrites += 1;
      });
      fixture.resetScrollHeightReads();

      let glideFrames = 0;
      const visited = new Set<number>();
      let now = performance.now();
      for (let step = 0; step < 200; step += 1) {
        now += stepMs;
        frames.flush(1, now);
        await Promise.resolve();
        if (fixture.motion.tail.glidingToTail) {
          glideFrames += 1;
          visited.add(fixture.viewport.scrollTop);
        }
        if (extentHoldPx(fixture.viewport) === 0 && !fixture.motion.tail.glidingToTail && step >= 4) {
          break;
        }
      }

      const reads = fixture.scrollHeightReads();
      const finalOffset = fixture.viewport.scrollTop;
      expect(finalOffset).toBe(1100);
      expect(extentHoldPx(fixture.viewport)).toBe(0);
      expect([...visited].some((offset) => offset > 1100 && offset < 1400)).toBe(true);

      unbindScrollportMotion(fixture.host);
      fixture.host.remove();
      vi.useRealTimers();
      return { spacerWrites, reads, glideFrames };
    }

    it.each(["undeclared_contraction", "direct_input"] as const)(
      "performs exactly one spacer write and O(1) extent reads across a %s settle glide",
      async (kind) => {
        const coarse = await measureSettleGlide(kind, 32);
        const fine = await measureSettleGlide(kind, 8);

        expect(coarse.spacerWrites).toBe(1);
        expect(fine.spacerWrites).toBe(1);
        expect(fine.glideFrames).toBeGreaterThan(coarse.glideFrames * 2);
        // Extent scrollHeight reads stay constant regardless of glide frame count.
        expect(fine.reads).toBe(coarse.reads);
      },
    );

    it("keeps held range through a press interrupting a settle glide, then closes once the press ends", async () => {
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
      const frames = stubAnimationFrames();
      const fixture = createScrollportFixture({
        clientHeight: 600,
        initialScrollHeight: 2000,
        initialScrollTop: 1400,
      });
      const shell = document.createElement("details");
      const press = document.createElement("summary");
      shell.appendChild(press);
      fixture.viewport.querySelector("section")!.prepend(shell);
      document.body.append(fixture.host);
      const rect = () => ({ top: 1500 - fixture.viewport.scrollTop, height: 0 }) as DOMRect;
      shell.getBoundingClientRect = rect;
      press.getBoundingClientRect = rect;

      // Undeclared contraction leaves offset 1400 held past tail 1100 and starts a settle glide.
      fixture.setNaturalScrollHeight(1700);
      fixture.motion.notifyLayoutMutated();
      frames.flush(1, performance.now());
      expect(extentHoldPx(fixture.viewport)).toBe(300);

      let now = 0;
      for (let step = 0; step < 20; step += 1) {
        now += 16;
        frames.flush(1, now);
        await Promise.resolve();
        if (fixture.motion.tail.glidingToTail && fixture.viewport.scrollTop < 1350) break;
      }
      expect(fixture.motion.tail.glidingToTail).toBe(true);
      const interruptedOffset = fixture.viewport.scrollTop;
      expect(interruptedOffset).toBeGreaterThan(1100);
      expect(interruptedOffset).toBeLessThan(1400);

      // A pointer press interrupts the settle glide and anchors the pressed control.
      fixture.host.dispatchEvent(new Event("pointerdown"));
      press.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 1 }));
      const change = fixture.motion.declareHeightChange(shell, "open");
      for (let i = 0; i < 4; i += 1) await Promise.resolve();
      expect(fixture.motion.tail.glidingToTail).toBe(false);

      // While the press is active, the spacer stays live and the offset does not move.
      for (let frame = 0; frame < 6; frame += 1) {
        now += 16;
        frames.flush(1, now);
        await Promise.resolve();
        expect(fixture.viewport.scrollTop).toBe(interruptedOffset);
        expect(extentHoldPx(fixture.viewport)).toBeGreaterThan(0);
      }

      // Ending the press releases the anchor and lets the tail bound close the held range.
      change.end();
      for (let step = 0; step < 80; step += 1) {
        now += 16;
        frames.flush(1, now);
        await Promise.resolve();
        if (extentHoldPx(fixture.viewport) === 0 && !fixture.motion.tail.glidingToTail && step >= 4) {
          break;
        }
      }
      expect(fixture.viewport.scrollTop).toBe(1100);
      expect(extentHoldPx(fixture.viewport)).toBe(0);

      unbindScrollportMotion(fixture.host);
      fixture.host.remove();
      vi.useRealTimers();
    });

    it("writes the spacer zero times on declared close/open at the tail and during a reveal glide", async () => {
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
      const frames = stubAnimationFrames();
      resetStreamScrollDebugForTests();
      localStorage.setItem("den:scroll-debug", "2");
      const extentHoldRecords: string[] = [];
      vi.spyOn(console, "info").mockImplementation((...args: unknown[]) => {
        const line = String(args[0] ?? "");
        if (line.includes("[den:scroll] extent-hold ")) extentHoldRecords.push(line);
      });

      const fixture = createScrollportFixture({
        clientHeight: 600,
        initialScrollHeight: 2000,
        initialScrollTop: 1400,
      });
      fixture.motion.tail.setTailPin(() => true);
      const shell = document.createElement("details");
      const press = document.createElement("summary");
      shell.appendChild(press);
      fixture.viewport.querySelector("section")!.prepend(shell);
      document.body.append(fixture.host);
      const rect = () => ({ top: 1500 - fixture.viewport.scrollTop, height: 0 }) as DOMRect;
      shell.getBoundingClientRect = rect;
      press.getBoundingClientRect = rect;

      // 1. Declared close at the tail: 0 spacer writes across all animation and settle frames.
      press.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 1 }));
      const closeChange = fixture.motion.declareHeightChange(shell, "close");
      for (const [i, height] of [1940, 1860, 1780, 1720, 1700].entries()) {
        fixture.setNaturalScrollHeight(height);
        fixture.motion.notifyLayoutMutated();
        frames.flush(4, (i + 1) * 16);
      }
      closeChange.end();
      frames.flush(4, 120);
      expect(extentHoldRecords).toHaveLength(0);
      expect(extentHoldPx(fixture.viewport)).toBe(0);

      // 2. Declared open at the tail: 0 spacer writes across all expansion frames.
      press.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 1 }));
      const openChange = fixture.motion.declareHeightChange(shell, "open");
      for (const [i, height] of [1760, 1840, 1920, 2000].entries()) {
        fixture.setNaturalScrollHeight(height);
        fixture.motion.notifyLayoutMutated();
        frames.flush(4, 140 + (i + 1) * 16);
      }
      openChange.end();
      frames.flush(4, 240);
      expect(extentHoldRecords).toHaveLength(0);
      expect(extentHoldPx(fixture.viewport)).toBe(0);

      // 3. Reveal glide with no active lease: 0 spacer writes across every glide step.
      fixture.motion.tail.setTailPin(() => false);
      const glide = fixture.motion.revealOffset(400, { motion: "settle" });
      for (let step = 1; step <= 40; step += 1) {
        frames.flush(2, 260 + step * 16);
        vi.advanceTimersByTime(16);
      }
      await glide;
      expect(fixture.viewport.scrollTop).toBe(400);
      expect(extentHoldRecords).toHaveLength(0);
      expect(extentHoldPx(fixture.viewport)).toBe(0);

      unbindScrollportMotion(fixture.host);
      fixture.host.remove();
    });

    it("emits zero mid-glide spacer writes during an undeclared-contraction settle glide and releases once at the tail", async () => {
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
      const frames = stubAnimationFrames();
      resetStreamScrollDebugForTests();
      localStorage.setItem("den:scroll-debug", "2");
      const extentHoldRecords: string[] = [];
      vi.spyOn(console, "info").mockImplementation((...args: unknown[]) => {
        const line = String(args[0] ?? "");
        if (line.includes("[den:scroll] extent-hold ")) extentHoldRecords.push(line);
      });

      const fixture = createScrollportFixture({
        clientHeight: 600,
        initialScrollHeight: 2000,
        initialScrollTop: 1400,
      });
      document.body.append(fixture.host);

      fixture.setNaturalScrollHeight(1700);
      fixture.motion.notifyLayoutMutated();
      frames.flush(1, 0);
      expect(extentHoldRecords).toHaveLength(1);
      expect(extentHoldRecords[0]).toContain("holders=undeclared_contraction");
      expect(extentHoldRecords[0]).toContain("to=300");

      // Extra layout notifications at the same offset do not rewrite the spacer.
      fixture.motion.notifyLayoutMutated();
      expect(extentHoldRecords).toHaveLength(1);

      let midGlideWrites = 0;
      let sawMidGlide = false;
      for (let frame = 1; frame <= 80; frame += 1) {
        frames.flush(1, frame * 16);
        vi.advanceTimersByTime(16);
        await Promise.resolve();
        if (fixture.motion.tail.glidingToTail) {
          sawMidGlide = true;
          midGlideWrites = extentHoldRecords.length - 1;
        }
      }
      expect(sawMidGlide).toBe(true);
      expect(midGlideWrites).toBe(0);
      expect(fixture.viewport.scrollTop).toBe(1100);
      expect(extentHoldPx(fixture.viewport)).toBe(0);
      // Exactly 2 spacer writes total: 1 acquire (to=300) and 1 release (to=0) when the glide ends.
      expect(extentHoldRecords).toHaveLength(2);
      expect(extentHoldRecords[1]).toContain("to=0");

      unbindScrollportMotion(fixture.host);
      fixture.host.remove();
    });
  });
});
