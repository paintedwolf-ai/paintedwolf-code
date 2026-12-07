// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { resetStreamScrollDebugForTests } from "../../chat/stream/den-scroll-debug.ts";
import { unbindScrollportMotion } from "./scrollport-motion.ts";
import type { ScrollportCommitSource } from "./scrollport-motion-types.ts";
import {
  createScrollportFixture,
  extentHoldPx,
  stubAnimationFrames,
  unbindTrackedScrollportMotion,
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

function captureSecondWrites(level: "1" | "2") {
  resetStreamScrollDebugForTests();
  localStorage.setItem("den:scroll-debug", level);
  const records: string[] = [];
  vi.spyOn(console, "info").mockImplementation((...args: unknown[]) => {
    const line = String(args[0] ?? "");
    if (line.includes("[den:scroll] second-write ")) records.push(line);
  });
  return records;
}

describe("ScrollportMotion single measure-phase layout correction", () => {
  it("runs press anchor drift and clamp handling in one measure-phase step with at most one write and zero second-write records", () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
    const frames = stubAnimationFrames();
    const secondWrites = captureSecondWrites("2");

    const fixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 1600,
      initialScrollTop: 1000,
    });
    document.body.append(fixture.host);

    const shell = document.createElement("details");
    const press = document.createElement("summary");
    shell.appendChild(press);
    fixture.viewport.querySelector("section")!.prepend(shell);

    let headerDocumentTop = 1200;
    const rect = () => ({ top: headerDocumentTop - fixture.viewport.scrollTop, height: 48 }) as DOMRect;
    shell.getBoundingClientRect = rect;
    press.getBoundingClientRect = rect;

    const commits: Array<{ source: ScrollportCommitSource; top: number }> = [];
    fixture.motion.subscribeCommits((source, position) => {
      commits.push({ source, top: position.top });
    });

    // Click pressed control at offset 1000 (viewport top = 200).
    press.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 1 }));
    const change = fixture.motion.declareHeightChange(shell, "close");

    // Same frame: sibling above shrinks by 80px (header document top 1200 -> 1120) AND
    // total content contracts from 1600 -> 1550, clamping scrollTop 1000 -> 950.
    // Computed against intendedOffsetY (1000), target is 1000 - 80 = 920 (within tail 950).
    headerDocumentTop = 1120;
    fixture.setNaturalScrollHeight(1550);
    fixture.motion.notifyLayoutMutated();

    // No synchronous write before the measure phase.
    expect(commits).toHaveLength(0);

    frames.flush(1, 16);

    // Exactly one application write in the frame, landing at 920 so header stays at viewport top 200.
    expect(commits).toEqual([{ source: "content_shift", top: 920 }]);
    expect(fixture.viewport.scrollTop).toBe(920);
    expect(headerDocumentTop - fixture.viewport.scrollTop).toBe(200);
    expect(secondWrites).toEqual([]);

    change.end();
    frames.flush(2, 32);
    unbindScrollportMotion(fixture.host);
  });

  it("replays the recorded oscillation sequence (279..104 while hold shrinks 332->275) monotonically with at most one write per frame", () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
    const frames = stubAnimationFrames();
    const secondWrites = captureSecondWrites("2");

    // 1. Unleased disclosure close at the tail: native clamps 332 -> 279 -> 245 -> 200 -> 197 -> 140 -> 104
    // must follow the tail monotonically with zero oscillation and at most one write per frame.
    const closeFixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 932,
      initialScrollTop: 332,
    });
    document.body.append(closeFixture.host);

    const shell = document.createElement("details");
    const press = document.createElement("summary");
    shell.appendChild(press);
    closeFixture.viewport.querySelector("section")!.prepend(shell);
    const rect = () => ({ top: 400 - closeFixture.viewport.scrollTop, height: 48 }) as DOMRect;
    shell.getBoundingClientRect = rect;
    press.getBoundingClientRect = rect;

    const closeWritesPerFrame: number[] = [];
    let frameWrites = 0;
    closeFixture.motion.subscribeCommits(() => {
      frameWrites += 1;
    });

    press.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 1 }));
    const change = closeFixture.motion.declareHeightChange(shell, "close");

    const clampSequence = [279, 245, 200, 197, 140, 104];
    const closePath: number[] = [closeFixture.viewport.scrollTop];
    for (let i = 0; i < clampSequence.length; i += 1) {
      frameWrites = 0;
      const tail = clampSequence[i]!;
      closeFixture.setNaturalScrollHeight(600 + tail);
      closeFixture.motion.notifyLayoutMutated();
      frames.flush(4, (i + 1) * 16);
      closeWritesPerFrame.push(frameWrites);
      closePath.push(closeFixture.viewport.scrollTop);
    }
    change.end();
    frames.flush(4, 160);

    expect(closePath).toEqual([332, 279, 245, 200, 197, 140, 104]);
    for (let i = 1; i < closePath.length; i += 1) {
      expect(closePath[i]!).toBeLessThanOrEqual(closePath[i - 1]!);
    }
    for (const count of closeWritesPerFrame) {
      expect(count).toBeLessThanOrEqual(1);
    }
    expect(extentHoldPx(closeFixture.viewport)).toBe(0);
    expect(secondWrites).toEqual([]);
    unbindScrollportMotion(closeFixture.host);

    // 2. Leased hold shrinking from 332 -> 275 while layout clamps transiently to 279, 245, 200, 197, 140, 161, 104:
    // the offset follows the shrinking lease monotonically with at most one write per frame and zero oscillation.
    const leasedFixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 932,
      initialScrollTop: 332,
    });
    document.body.append(leasedFixture.host);
    const lease = leasedFixture.motion.extent.acquire("undeclared_contraction", 332, {
      caller: "test:replay",
    });

    const leaseWritesPerFrame: number[] = [];
    let leaseFrameWrites = 0;
    leasedFixture.motion.subscribeCommits(() => {
      leaseFrameWrites += 1;
    });

    const leaseSteps = [
      { naturalTail: 279, floor: 332 },
      { naturalTail: 245, floor: 320 },
      { naturalTail: 200, floor: 310 },
      { naturalTail: 197, floor: 300 },
      { naturalTail: 140, floor: 290 },
      { naturalTail: 161, floor: 282 },
      { naturalTail: 104, floor: 275 },
    ];
    const leasedPath: number[] = [leasedFixture.viewport.scrollTop];
    for (let i = 0; i < leaseSteps.length; i += 1) {
      leaseFrameWrites = 0;
      const step = leaseSteps[i]!;
      lease.lower(step.floor, "test:shrink");
      leasedFixture.setNaturalScrollHeight(600 + step.naturalTail);
      leasedFixture.motion.notifyLayoutMutated();
      frames.flush(1, (i + 1) * 16);
      leaseWritesPerFrame.push(leaseFrameWrites);
      leasedPath.push(leasedFixture.viewport.scrollTop);
    }

    for (let i = 1; i < leasedPath.length; i += 1) {
      expect(leasedPath[i]!).toBeLessThanOrEqual(leasedPath[i - 1]! + 1);
    }
    expect(leasedPath[leasedPath.length - 1]).toBe(275);
    for (const count of leaseWritesPerFrame) {
      expect(count).toBeLessThanOrEqual(1);
    }
    expect(secondWrites).toEqual([]);
    lease.release("test:done");
    unbindScrollportMotion(leasedFixture.host);
  });

  it("emits a second-write record at trace level 2 when two application writes happen in one frame, and resets on the next frame", () => {
    const frames = stubAnimationFrames();
    const level2Records = captureSecondWrites("2");

    const fixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 500,
    });
    fixture.host.dataset.testid = "chat-stream";
    document.body.append(fixture.host);

    // Two application writes in the same frame emit one second-write record naming both sources.
    fixture.motion.commit(600, "layout_compensation");
    fixture.motion.commit(650, "content_shift");
    expect(level2Records).toHaveLength(1);
    expect(level2Records[0]).toContain("host=chat-stream");
    expect(level2Records[0]).toContain("firstSource=layout_compensation");
    expect(level2Records[0]).toContain("secondSource=content_shift");

    // Flushing the scrollport frame resets the per-frame tracker, so a write in the next frame is clean.
    frames.flush(4, 16);
    fixture.motion.commit(700, "reveal");
    expect(level2Records).toHaveLength(1);

    // Non-application sources (thumb_drag, track_click) do not emit second-write.
    fixture.motion.commit(720, "thumb_drag");
    fixture.motion.commit(740, "track_click");
    expect(level2Records).toHaveLength(1);

    unbindScrollportMotion(fixture.host);

    // Level 1 does not emit second-write.
    const level1Records = captureSecondWrites("1");
    const fixture1 = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 500,
    });
    fixture1.motion.commit(600, "layout_compensation");
    fixture1.motion.commit(650, "content_shift");
    expect(level1Records).toEqual([]);
    unbindScrollportMotion(fixture1.host);
  });

  it("preserves the new open press anchor when a close is reversed mid-motion and followed by a clamp on the next frame", () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
    const frames = stubAnimationFrames();
    const secondWrites = captureSecondWrites("2");

    const fixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 1600,
      initialScrollTop: 1000,
    });
    document.body.append(fixture.host);

    const shell = document.createElement("details");
    const press = document.createElement("summary");
    shell.appendChild(press);
    fixture.viewport.querySelector("section")!.prepend(shell);

    let headerDocumentTop = 1200;
    const rect = () => ({ top: headerDocumentTop - fixture.viewport.scrollTop, height: 48 }) as DOMRect;
    shell.getBoundingClientRect = rect;
    press.getBoundingClientRect = rect;

    // Begin a close at the tail: frame 1 contracts 1600 -> 1540, adopting clamped offset 940.
    press.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 1 }));
    const closeChange = fixture.motion.declareHeightChange(shell, "close");
    fixture.setNaturalScrollHeight(1540);
    fixture.motion.notifyLayoutMutated();
    frames.flush(1, 16);
    expect(fixture.viewport.scrollTop).toBe(940);
    const reversedHeaderTop = headerDocumentTop - fixture.viewport.scrollTop;
    expect(reversedHeaderTop).toBe(260);

    // Reverse mid-close into an open on the same header.
    closeChange.end();
    press.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 1 }));
    const openChange = fixture.motion.declareHeightChange(shell, "open");

    // Next frame: sibling above shrinks by 50px while total height clamps 1540 -> 1520 (940 -> 920).
    // Target is 940 - 50 = 890 <= 920; the new open's press anchor must survive the clamp and carry to 890.
    headerDocumentTop = 1150;
    fixture.setNaturalScrollHeight(1520);
    fixture.motion.notifyLayoutMutated();
    frames.flush(1, 32);
    expect(fixture.viewport.scrollTop).toBe(890);
    expect(headerDocumentTop - fixture.viewport.scrollTop).toBe(reversedHeaderTop);

    // Following frame: sibling above grows by 30px as the open continues; the press anchor is still active.
    headerDocumentTop = 1180;
    fixture.setNaturalScrollHeight(1580);
    fixture.motion.notifyLayoutMutated();
    frames.flush(1, 48);
    expect(fixture.viewport.scrollTop).toBe(920);
    expect(headerDocumentTop - fixture.viewport.scrollTop).toBe(reversedHeaderTop);
    expect(secondWrites).toEqual([]);

    openChange.end();
    frames.flush(2, 64);
    unbindScrollportMotion(fixture.host);
  });

  it("adopts a native clamp during an unpinned keyboard close without holding range past the tail", () => {
    const frames = stubAnimationFrames();
    const fixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 1600,
      initialScrollTop: 1000,
    });
    document.body.append(fixture.host);
    fixture.motion.tail.setTailPin(() => false);

    const shell = document.createElement("details");
    const press = document.createElement("summary");
    shell.appendChild(press);
    fixture.viewport.querySelector("section")!.prepend(shell);

    const writes: number[] = [];
    fixture.motion.subscribeCommits((_source, pos) => {
      writes.push(pos.top);
    });

    // Keyboard toggle (detail === 0) starts a declared close with no pointer press anchor.
    press.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 0 }));
    const closeChange = fixture.motion.declareHeightChange(shell, "close");

    fixture.setNaturalScrollHeight(1400);
    fixture.motion.notifyLayoutMutated();
    frames.flush(1, 16);

    expect(fixture.viewport.scrollTop).toBe(800);
    expect(extentHoldPx(fixture.viewport)).toBe(0);
    expect(writes).toEqual([]);

    closeChange.end();
    frames.flush(2, 32);
    expect(fixture.viewport.scrollTop).toBe(800);
    expect(extentHoldPx(fixture.viewport)).toBe(0);
    expect(writes).toEqual([]);
    unbindScrollportMotion(fixture.host);
  });

  it("adopts a native clamp after releaseTailRange without holding range past the tail", () => {
    const frames = stubAnimationFrames();
    const fixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 1600,
      initialScrollTop: 1000,
    });
    document.body.append(fixture.host);
    fixture.motion.tail.setTailPin(() => false);

    const writes: number[] = [];
    fixture.motion.subscribeCommits((_source, pos) => {
      writes.push(pos.top);
    });

    fixture.motion.tail.releaseTailRange();
    fixture.setNaturalScrollHeight(1400);
    fixture.motion.notifyLayoutMutated();
    frames.flush(1, 16);

    expect(fixture.viewport.scrollTop).toBe(800);
    expect(extentHoldPx(fixture.viewport)).toBe(0);
    expect(writes).toEqual([]);
    unbindScrollportMotion(fixture.host);
  });

  it("preserves the direct-input lease floor when a wheel event arrives after a contraction clamp before layout notifies", () => {
    const frames = stubAnimationFrames();
    const fixture = createScrollportFixture({
      clientHeight: 558,
      initialScrollHeight: 2573,
      initialScrollTop: 1998,
    });
    document.body.append(fixture.host);
    fixture.motion.tail.setTailPin(() => false);

    const commits: Array<{ source: string; top: number }> = [];
    fixture.motion.subscribeCommits((source, pos) => {
      commits.push({ source, top: pos.top });
    });

    // Wheel stream active at 1998 (height 2573, tail 2015).
    fixture.motion.input.noteNativeInput("wheel");
    expect(fixture.viewport.scrollTop).toBe(1998);

    // Content contracts 2573 -> 2325, clamping scrollTop 1998 -> 1767, and another wheel event
    // arrives before ResizeObserver notifies layout.
    fixture.setNaturalScrollHeight(2325, { notify: false });
    expect(fixture.viewport.scrollTop).toBe(1767);
    fixture.motion.input.noteNativeInput("wheel");
    fixture.viewport.dispatchEvent(new Event("scroll"));

    // Layout observation publishes the retained spacer and the measure phase restores 1998.
    fixture.motion.notifyLayoutMutated();
    frames.flush(1, 16);

    expect(extentHoldPx(fixture.viewport)).toBe(231);
    expect(fixture.viewport.scrollTop).toBe(1998);
    expect(commits).toEqual([{ source: "layout_compensation", top: 1998 }]);
    unbindScrollportMotion(fixture.host);
  });

  it("never acquires undeclared_contraction or oscillates when a declared close outlives prior wheel settle", () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
    const frames = stubAnimationFrames();
    const fixture = createScrollportFixture({
      clientHeight: 558,
      initialScrollHeight: 1934,
      initialScrollTop: 1376,
    });
    document.body.append(fixture.host);
    fixture.motion.tail.setTailPin(() => false);

    const shell = document.createElement("div");
    fixture.viewport.append(shell);
    const commits: Array<{ source: string; top: number }> = [];
    fixture.motion.subscribeCommits((source, pos) => {
      commits.push({ source, top: pos.top });
    });

    // Reader wheels within DIRECT_INPUT_SETTLE_MS (600ms) before clicking a disclosure to close.
    fixture.motion.input.noteNativeInput("wheel");
    vi.advanceTimersByTime(300);

    // Declared close starts while the prior wheel is already quiet (>150ms) but inside
    // DIRECT_INPUT_SETTLE_MS (600ms), with zero held range.
    const closeChange = fixture.motion.declareHeightChange(shell, "close");

    const samples: number[] = [fixture.viewport.scrollTop];
    for (const [step, height] of [1911, 1862, 1821, 1792, 1721].entries()) {
      if (step === 2) vi.advanceTimersByTime(400);
      fixture.setNaturalScrollHeight(height);
      fixture.motion.notifyLayoutMutated();
      frames.flush(1, (step + 1) * 16);
      samples.push(fixture.viewport.scrollTop);
      expect(extentHoldPx(fixture.viewport)).toBe(0);
    }
    closeChange.end();
    frames.flush(2, 128);

    // Strictly monotonic tail-follow with zero layout_compensation bounce.
    expect(samples).toEqual([1376, 1353, 1304, 1263, 1234, 1163]);
    expect(commits).toEqual([]);
    unbindScrollportMotion(fixture.host);
  });

  it("does not lower an undeclared_contraction lease on repeated notifyLayoutMutated before a pending clamp restores", () => {
    const frames = stubAnimationFrames();
    const fixture = createScrollportFixture({
      clientHeight: 558,
      initialScrollHeight: 1934,
      initialScrollTop: 1376,
    });
    document.body.append(fixture.host);
    fixture.motion.tail.setTailPin(() => false);

    // First undeclared contraction acquires the lease at 1376 (hold=72).
    fixture.setNaturalScrollHeight(1862);
    fixture.motion.notifyLayoutMutated();
    frames.flush(1, 16);
    expect(fixture.viewport.scrollTop).toBe(1376);
    expect(extentHoldPx(fixture.viewport)).toBe(72);

    // Second contraction clamps scrollTop 1376 -> 1347; two back-to-back layout notifications
    // arrive before the measure frame restores scrollTop.
    fixture.setNaturalScrollHeight(1833);
    expect(fixture.viewport.scrollTop).toBe(1347);
    fixture.motion.notifyLayoutMutated();
    expect(extentHoldPx(fixture.viewport)).toBe(101);
    fixture.motion.notifyLayoutMutated();
    expect(extentHoldPx(fixture.viewport)).toBe(101);

    frames.flush(1, 32);
    expect(fixture.viewport.scrollTop).toBe(1376);
    expect(extentHoldPx(fixture.viewport)).toBe(101);
    unbindScrollportMotion(fixture.host);
  });
});
