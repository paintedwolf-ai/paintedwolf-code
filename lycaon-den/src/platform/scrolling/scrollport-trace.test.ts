// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  resetStreamScrollDebugForTests,
} from "../../chat/stream/den-scroll-debug.ts";
import { createTranscriptRowMeasurements } from "../../chat/transcript/layout/transcript-row-measurements.ts";
import {
  bindScrollportMotion,
  bindScrollportNativeInput,
  unbindScrollportMotion,
} from "./scrollport-motion.ts";
import { SCROLLPORT_EXTENT_HOLD_ATTR } from "./scrollport-motion-types.ts";
import {
  createScrollportFixture,
  stubAnimationFrames,
  unbindTrackedScrollportMotion,
  wheel,
} from "./scrollport-motion-test-harness.ts";

type ParsedTraceRecord = {
  event: string;
  fields: Record<string, string>;
};

function parseTraceLine(line: string): ParsedTraceRecord | null {
  if (!line.startsWith("[den:scroll] ")) return null;
  const rest = line.slice("[den:scroll] ".length).trim();
  const [event, ...parts] = rest.split(" ");
  if (!event) return null;
  const fields: Record<string, string> = {};
  let currentKey: string | null = null;
  for (const part of parts) {
    const eq = part.indexOf("=");
    if (eq > 0 && /^[a-zA-Z0-9_-]+$/.test(part.slice(0, eq))) {
      currentKey = part.slice(0, eq);
      fields[currentKey] = part.slice(eq + 1);
    } else if (currentKey) {
      fields[currentKey] = `${fields[currentKey]} ${part}`;
    }
  }
  return { event, fields };
}

function captureScrollDebug(level: "1" | "2") {
  resetStreamScrollDebugForTests();
  localStorage.setItem("den:scroll-debug", level);
  const records: ParsedTraceRecord[] = [];
  vi.spyOn(console, "info").mockImplementation((...args: unknown[]) => {
    const line = String(args[0] ?? "");
    const parsed = parseTraceLine(line);
    if (parsed) records.push(parsed);
  });
  return {
    records,
    ofEvent: (event: string) => records.filter((r) => r.event === event),
  };
}

/**
 * Instruments a viewport's `scrollTop`, `scrollBy`, and extent-hold spacer so every
 * physical write can be paired with its level-2 trace record (I5).
 */
function instrumentCompleteness(
  viewport: HTMLElement,
  records: readonly ParsedTraceRecord[],
) {
  let nativeClampActive = false;
  const writes: Array<{
    from: number;
    to: number;
    recordIndexAtWrite: number;
    matchedRecord?: ParsedTraceRecord;
  }> = [];

  let currentTop = viewport.scrollTop;
  Object.defineProperty(viewport, "scrollTop", {
    configurable: true,
    get: () => currentTop,
    set: (value: number) => {
      const next = Number(value);
      const from = currentTop;
      currentTop = next;
      if (nativeClampActive) return;
      const commits = records.filter((r) => r.event === "commit");
      const matched = commits.at(-1);
      const idx = records.length - 1;
      writes.push({
        from,
        to: next,
        recordIndexAtWrite: idx,
        matchedRecord: matched && matched.fields.source && matched.fields.host ? matched : undefined,
      });
    },
  });

  // `mockScrollerMotion` routes `scrollBy` through `viewport.scrollTop`, so the
  // setter above captures both direct writes and `scrollBy` calls without double-counting.

  const usedCommitIndices = new Set<number>();
  return {
    withNativeClamp<T>(run: () => T): T {
      nativeClampActive = true;
      try {
        return run();
      } finally {
        nativeClampActive = false;
      }
    },
    unrecordedWrites() {
      usedCommitIndices.clear();
      const unrecorded: typeof writes = [];
      for (const write of writes) {
        // Find a distinct commit record emitted right before this write.
        let foundIndex = -1;
        for (let i = write.recordIndexAtWrite; i >= 0; i -= 1) {
          if (usedCommitIndices.has(i)) continue;
          const rec = records[i]!;
          if (rec.event === "commit" && rec.fields.source && rec.fields.host) {
            foundIndex = i;
            break;
          }
        }
        if (foundIndex >= 0) {
          usedCommitIndices.add(foundIndex);
        } else {
          unrecorded.push(write);
        }
      }
      return unrecorded;
    },
    writeCount: () => writes.length,
  };
}

beforeEach(() => {
  resetStreamScrollDebugForTests();
  localStorage.removeItem("den:scroll-debug");
});

afterEach(() => {
  unbindTrackedScrollportMotion();
  resetStreamScrollDebugForTests();
  localStorage.removeItem("den:scroll-debug");
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("I5 trace completeness", () => {
  it("records every scrollTop write with a source and host, and every spacer resize as extent-hold", () => {
    vi.useFakeTimers();
    const frames = stubAnimationFrames();
    const trace = captureScrollDebug("2");
    const fixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 1400,
    });
    fixture.host.dataset.testid = "chat-stream";
    document.body.appendChild(fixture.host);
    const checker = instrumentCompleteness(fixture.viewport, trace.records);
    const stopInput = bindScrollportNativeInput(fixture.motion);

    // 1. Direct commits across multiple sources.
    fixture.motion.commit(1200, "jump");
    fixture.motion.commit(1300, "restore_anchor");
    fixture.motion.commit(1400, "repin_tail");

    // 2. Relative content shift.
    fixture.motion.shiftContent(-50, 1400);

    // 3. Disclosure contraction creates and clears a spacer (extent-hold).
    const shell = document.createElement("div");
    const inner = fixture.viewport.firstElementChild!;
    inner.insertBefore(shell, inner.firstChild);
    vi.spyOn(shell, "getBoundingClientRect").mockReturnValue(new DOMRect(0, 100, 400, 300));
    shell.dispatchEvent(new MouseEvent("click", { bubbles: true, detail: 1 }));
    const change = fixture.motion.declareHeightChange(shell, { contraction: 200 });
    expect(fixture.viewport.querySelector(`[${SCROLLPORT_EXTENT_HOLD_ATTR}]`)).not.toBeNull();
    change.end();

    // 4. Native clamp restoration (layout_compensation).
    fixture.motion.commit(1400, "jump");
    checker.withNativeClamp(() => {
      fixture.setNaturalScrollHeight(1800, { notify: true });
    });

    // 5. Wheel stream settle at range end -> range_end_reseat, then pointermove -> pointer_reseat.
    fixture.motion.commit(fixture.motion.extent.nativeMaxOffsetY(), "jump");
    fixture.viewport.dispatchEvent(wheel({ deltaY: 12 }));
    vi.advanceTimersByTime(200);
    fixture.host.dispatchEvent(new Event("pointermove"));
    frames.flush(4, 16);

    // Dispose clears any remaining spacer.
    stopInput();
    unbindScrollportMotion(fixture.host);
    fixture.host.remove();

    expect(checker.writeCount()).toBeGreaterThan(0);
    expect(checker.unrecordedWrites()).toEqual([]);

    const commits = trace.ofEvent("commit");
    expect(commits.some((r) => r.fields.source === "range_end_reseat")).toBe(true);
    expect(commits.some((r) => r.fields.source === "pointer_reseat")).toBe(true);
    for (const commit of commits) {
      expect(commit.fields.host).toBe("chat-stream");
      expect(commit.fields.source).toBeTruthy();
    }

    const holds = trace.ofEvent("extent-hold");
    expect(holds.length).toBeGreaterThanOrEqual(2);
    for (const hold of holds) {
      expect(hold.fields.host).toBe("chat-stream");
      expect(hold.fields.from).toBeDefined();
      expect(hold.fields.to).toBeDefined();
      expect(hold.fields.contribution).toBeDefined();
      expect(hold.fields.natural).toBeDefined();
      expect(hold.fields.clientHeight).toBeDefined();
      expect(hold.fields.offset).toBeDefined();
      expect(hold.fields.holders).toBeTruthy();
      expect(hold.fields.caller).toBeTruthy();
    }
  });
});

describe("ScrollportTrace records", () => {
  it("tags every commit record with its host element so scrollports are told apart", () => {
    stubAnimationFrames();
    const trace = captureScrollDebug("2");
    const chat = createScrollportFixture({ initialScrollTop: 1000 });
    chat.host.dataset.testid = "chat-stream";

    const sideHost = document.createElement("div");
    sideHost.className = "side-rail";
    const sideViewport = document.createElement("div");
    sideHost.appendChild(sideViewport);
    Object.defineProperties(sideViewport, {
      clientHeight: { value: 400, configurable: true },
      scrollHeight: { value: 1200, configurable: true },
      scrollTop: { value: 0, writable: true, configurable: true },
      scrollLeft: { value: 0, writable: true, configurable: true },
    });
    const sideMotion = bindScrollportMotion(sideHost, sideViewport, sideViewport);

    chat.motion.commit(900, "jump");
    sideMotion.commit(250, "reveal");
    unbindScrollportMotion(sideHost);

    const commits = trace.ofEvent("commit");
    expect(commits).toHaveLength(2);
    expect(commits[0]?.fields).toMatchObject({ host: "chat-stream", source: "jump" });
    expect(commits[1]?.fields).toMatchObject({ host: "div.side-rail", source: "reveal" });
  });

  it("records extent-hold at level 2 only, with claim and caller on creation and clear", () => {
    stubAnimationFrames();
    const level1 = captureScrollDebug("1");
    const fixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 1400,
    });
    fixture.host.dataset.testid = "chat-stream";
    document.body.appendChild(fixture.host);
    const shell = document.createElement("div");
    fixture.viewport.firstElementChild!.insertBefore(shell, fixture.viewport.firstElementChild!.firstChild);
    vi.spyOn(shell, "getBoundingClientRect").mockReturnValue(new DOMRect(0, 100, 400, 300));
    shell.dispatchEvent(new MouseEvent("click", { bubbles: true, detail: 1 }));
    const first = fixture.motion.declareHeightChange(shell, { contraction: 150 });
    first.end();
    expect(level1.ofEvent("extent-hold")).toHaveLength(0);
    fixture.host.remove();

    // Now switch to level 2 and verify creation and clear both record extent-hold.
    const level2 = captureScrollDebug("2");
    fixture.motion.dispose();
    const fixture2 = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 1400,
    });
    fixture2.host.dataset.testid = "chat-stream";
    document.body.appendChild(fixture2.host);
    const shell2 = document.createElement("div");
    fixture2.viewport.firstElementChild!.insertBefore(shell2, fixture2.viewport.firstElementChild!.firstChild);
    vi.spyOn(shell2, "getBoundingClientRect").mockReturnValue(new DOMRect(0, 100, 400, 300));
    shell2.dispatchEvent(new MouseEvent("click", { bubbles: true, detail: 1 }));
    const second = fixture2.motion.declareHeightChange(shell2, { contraction: 150 });
    second.end();
    fixture2.motion.dispose();
    fixture2.host.remove();

    const holds = level2.ofEvent("extent-hold");
    expect(holds.length).toBeGreaterThanOrEqual(2);
    expect(holds[0]?.fields).toMatchObject({
      host: "chat-stream",
      from: "0",
      to: "150",
      contribution: "150",
      natural: "2000",
      clientHeight: "600",
      offset: "1400",
      caller: "declareHeightChange",
    });
    expect(holds[0]?.fields.holders).toContain("contraction");
    expect(holds.at(-1)?.fields).toMatchObject({
      host: "chat-stream",
      from: "150",
      to: "0",
      contribution: "0",
      caller: "scheduleRetainedExtentReclaim",
    });
  });

  it("records offset-reversal with both sources inside a disclosure motion, and stays silent otherwise", () => {
    stubAnimationFrames();
    const trace = captureScrollDebug("1");
    const fixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 1000,
    });
    fixture.host.dataset.testid = "chat-stream";
    const shell = document.createElement("div");
    fixture.viewport.firstElementChild!.appendChild(shell);

    // Opposite moves outside a disclosure motion do not record offset-reversal.
    fixture.motion.commit(900, "jump");
    fixture.motion.commit(950, "repin_tail");
    expect(trace.ofEvent("offset-reversal")).toHaveLength(0);

    // Monotonic moves inside a disclosure motion do not record offset-reversal.
    const monotonic = fixture.motion.declareHeightChange(shell);
    fixture.motion.commit(900, "content_shift");
    fixture.motion.commit(860, "tail_bound");
    monotonic.end();
    expect(trace.ofEvent("offset-reversal")).toHaveLength(0);

    // Reversing direction inside one disclosure motion records both sources.
    const reversing = fixture.motion.declareHeightChange(shell);
    fixture.motion.commit(800, "content_shift");
    fixture.motion.commit(869, "layout_compensation");
    reversing.end();

    const reversals = trace.ofEvent("offset-reversal");
    expect(reversals).toHaveLength(1);
    expect(reversals[0]?.fields).toMatchObject({
      host: "chat-stream",
      previousSource: "content_shift",
      source: "layout_compensation",
      previousDelta: "-60",
      delta: "69",
    });
  });

  it("records natural-height-transient within three frames with resized row and hovered element", () => {
    const frames = stubAnimationFrames();
    const trace = captureScrollDebug("1");
    const fixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 1000,
    });
    fixture.host.dataset.testid = "chat-stream";

    // Stub :hover query so the hovered header is reported deterministically.
    const header = document.createElement("button");
    header.className = "den-transcript-disclosure-header";
    const origQueryAll = document.querySelectorAll.bind(document);
    vi.spyOn(document, "querySelectorAll").mockImplementation((selector: string) => {
      if (selector === ":hover") return [header] as unknown as NodeListOf<Element>;
      return origQueryAll(selector);
    });

    // Attach transcript row measurements and seed row-42 at 120 px.
    let row42Height = 120;
    const row42 = document.createElement("div");
    fixture.viewport.firstElementChild!.appendChild(row42);
    const measurements = createTranscriptRowMeasurements({
      viewport: () => fixture.viewport,
      identity: (el) => (el === row42 ? { key: "row-42", index: 4 } : null),
      generation: () => 0,
      read: () => row42Height,
      virtualSize: () => 120,
      publish: () => {},
    });
    measurements.measure([row42]);
    // Establish baseline natural height.
    fixture.motion.notifyLayoutMutated();
    frames.flush(1, 16);

    // Frame 0: row-42 drops by 69 px and natural height drops to 1931.
    row42Height = 51;
    measurements.measure([row42]);
    fixture.setNaturalScrollHeight(1931, { notify: false });
    fixture.motion.notifyLayoutMutated();

    // Advance 2 frames (within the 3-frame window).
    frames.flush(2, 32);

    // Row-42 and natural height return to baseline.
    row42Height = 120;
    measurements.measure([row42]);
    fixture.setNaturalScrollHeight(2000, { notify: false });
    fixture.motion.notifyLayoutMutated();

    const transients = trace.ofEvent("natural-height-transient");
    expect(transients).toHaveLength(1);
    expect(transients[0]?.fields).toMatchObject({
      host: "chat-stream",
      baseline: "2000",
      peak: "1931",
      delta: "-69",
      frames: "2",
      hovered: "button.den-transcript-disclosure-header",
    });
    expect(transients[0]?.fields.rows).toContain("row-42:120->51");
    measurements.dispose();
  });

  it("reports rows entering and leaving the mounted range with virtual and mounted heights, and ignores changes lasting over three frames", () => {
    const frames = stubAnimationFrames();
    const trace = captureScrollDebug("1");
    const fixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 1000,
    });
    fixture.host.dataset.testid = "chat-stream";

    const enteringRow = document.createElement("div");
    fixture.viewport.firstElementChild!.appendChild(enteringRow);
    const measurements = createTranscriptRowMeasurements({
      viewport: () => fixture.viewport,
      identity: (el) => (el === enteringRow ? { key: "row-enter", index: 7 } : null),
      generation: () => 0,
      read: () => 133,
      virtualSize: () => 64,
      publish: () => {},
    });

    // Establish baseline.
    fixture.motion.notifyLayoutMutated();

    // Row enters (virtual=64, mounted=133 -> +69) and natural height jumps +69.
    measurements.measure([enteringRow]);
    fixture.setNaturalScrollHeight(2069, { notify: false });
    fixture.motion.notifyLayoutMutated();

    // 1 frame later, row leaves and natural height returns.
    frames.flush(1, 16);
    measurements.forget(enteringRow);
    fixture.setNaturalScrollHeight(2000, { notify: false });
    fixture.motion.notifyLayoutMutated();

    const transients = trace.ofEvent("natural-height-transient");
    expect(transients).toHaveLength(1);
    expect(transients[0]?.fields.rows).toContain("+row-enter(virtual=64,mounted=133)");
    expect(transients[0]?.fields.rows).toContain("-row-enter(virtual=64,mounted=133)");

    // A height change that stays away for 4 frames is NOT a transient.
    fixture.setNaturalScrollHeight(1900, { notify: false });
    fixture.motion.notifyLayoutMutated();
    frames.flush(4, 64);
    fixture.setNaturalScrollHeight(2000, { notify: false });
    fixture.motion.notifyLayoutMutated();
    expect(trace.ofEvent("natural-height-transient")).toHaveLength(1);
    measurements.dispose();
  });

  it("detects a one-frame spike injected into a monotonic contraction", () => {
    const frames = stubAnimationFrames();
    const trace = captureScrollDebug("1");
    const fixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 2695,
      initialScrollTop: 2034,
    });
    fixture.host.dataset.testid = "chat-stream";

    fixture.motion.notifyLayoutMutated();
    frames.flush(1, 16);
    fixture.setNaturalScrollHeight(2650, { notify: false });
    fixture.motion.notifyLayoutMutated();
    frames.flush(1, 16);
    // One-frame +69 px spike while contracting.
    fixture.setNaturalScrollHeight(2719, { notify: false });
    fixture.motion.notifyLayoutMutated();
    frames.flush(1, 16);
    // Contraction resumes below the pre-spike height.
    fixture.setNaturalScrollHeight(2600, { notify: false });
    fixture.motion.notifyLayoutMutated();

    const transients = trace.ofEvent("natural-height-transient");
    expect(transients).toHaveLength(1);
    expect(transients[0]?.fields).toMatchObject({
      host: "chat-stream",
      baseline: "2650",
      peak: "2719",
      delta: "69",
      frames: "1",
    });
  });

  it("detects a one-frame spike injected into a monotonic growth", () => {
    const frames = stubAnimationFrames();
    const trace = captureScrollDebug("1");
    const fixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 1400,
    });
    fixture.host.dataset.testid = "chat-stream";

    fixture.motion.notifyLayoutMutated();
    frames.flush(1, 16);
    fixture.setNaturalScrollHeight(2050, { notify: false });
    fixture.motion.notifyLayoutMutated();
    frames.flush(1, 16);
    // One-frame +69 px overshoot during growth.
    fixture.setNaturalScrollHeight(2169, { notify: false });
    fixture.motion.notifyLayoutMutated();
    frames.flush(1, 16);
    // Growth resumes at 2100.
    fixture.setNaturalScrollHeight(2100, { notify: false });
    fixture.motion.notifyLayoutMutated();

    const transients = trace.ofEvent("natural-height-transient");
    expect(transients).toHaveLength(1);
    expect(transients[0]?.fields).toMatchObject({
      host: "chat-stream",
      baseline: "2050",
      peak: "2169",
      delta: "119",
      frames: "1",
    });
  });

  it("skips virtualSize lookups and emits no trace logs when tracing is off, without changing reseat behavior", () => {
    vi.useFakeTimers();
    const frames = stubAnimationFrames();
    resetStreamScrollDebugForTests();
    localStorage.setItem("den:scroll-debug", "0");
    const infoSpy = vi.spyOn(console, "info").mockImplementation(() => {});

    const fixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 1400,
    });
    fixture.host.dataset.testid = "chat-stream";
    document.body.appendChild(fixture.host);
    const stopInput = bindScrollportNativeInput(fixture.motion);

    const virtualSize = vi.fn(() => 100);
    const row = document.createElement("div");
    fixture.viewport.firstElementChild!.appendChild(row);
    const measurements = createTranscriptRowMeasurements({
      viewport: () => fixture.viewport,
      identity: () => ({ key: "row-off", index: 0 }),
      generation: () => 0,
      read: () => 120,
      virtualSize,
      publish: () => {},
    });
    measurements.measure([row]);
    measurements.forget(row);
    expect(virtualSize).not.toHaveBeenCalled();

    // Reseat still toggles scrollTop and lands back at nativeMaxOffsetY without logging.
    const writes: number[] = [];
    let currentTop = fixture.viewport.scrollTop;
    Object.defineProperty(fixture.viewport, "scrollTop", {
      configurable: true,
      get: () => currentTop,
      set: (value: number) => {
        currentTop = Number(value);
        writes.push(currentTop);
      },
    });
    fixture.viewport.dispatchEvent(wheel({ deltaY: 12 }));
    vi.advanceTimersByTime(200);
    fixture.host.dispatchEvent(new Event("pointermove"));
    frames.flush(2, 16);

    expect(writes.length).toBeGreaterThanOrEqual(4);
    expect(currentTop).toBe(1400);
    expect(infoSpy).not.toHaveBeenCalled();

    measurements.dispose();
    stopInput();
    unbindScrollportMotion(fixture.host);
    fixture.host.remove();
  });

  it("records leave and enter when a mounted row element is recycled for a new key, and stops ticking when settled", () => {
    const frames = stubAnimationFrames();
    const trace = captureScrollDebug("1");
    const fixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 1000,
    });
    fixture.host.dataset.testid = "chat-stream";

    let currentKey = "row-a";
    let currentHeight = 100;
    const rowEl = document.createElement("div");
    fixture.viewport.firstElementChild!.appendChild(rowEl);
    const measurements = createTranscriptRowMeasurements({
      viewport: () => fixture.viewport,
      identity: (el) => (el === rowEl ? { key: currentKey, index: 1 } : null),
      generation: () => 0,
      read: () => currentHeight,
      virtualSize: (key) => (key === "row-a" ? 100 : 169),
      publish: () => {},
    });

    measurements.measure([rowEl]);
    fixture.motion.notifyLayoutMutated();
    // Flush once to settle the baseline; no further rAF should be scheduled while idle.
    const rafCallsBeforeIdleFlush = vi.mocked(requestAnimationFrame).mock.calls.length;
    frames.flush(1, 16);
    expect(vi.mocked(requestAnimationFrame).mock.calls.length).toBe(rafCallsBeforeIdleFlush);

    // Recycle the same DOM element to row-b during a one-frame excursion.
    currentKey = "row-b";
    currentHeight = 169;
    measurements.measure([rowEl]);
    fixture.setNaturalScrollHeight(2069, { notify: false });
    fixture.motion.notifyLayoutMutated();

    frames.flush(1, 16);
    fixture.setNaturalScrollHeight(2000, { notify: false });
    fixture.motion.notifyLayoutMutated();

    const transients = trace.ofEvent("natural-height-transient");
    expect(transients).toHaveLength(1);
    expect(transients[0]?.fields.rows).toContain("-row-a(virtual=100,mounted=100)");
    expect(transients[0]?.fields.rows).toContain("+row-b(virtual=169,mounted=169)");

    // After returning to baseline, one frame flush clears pending work and stops rAF.
    const rafCallsAfterReturn = vi.mocked(requestAnimationFrame).mock.calls.length;
    frames.flush(1, 16);
    expect(vi.mocked(requestAnimationFrame).mock.calls.length).toBe(rafCallsAfterReturn);
    measurements.dispose();
  });

  it("formats hovered element labels across testid, role, plain tag, and empty :hover in transient logs", () => {
    const frames = stubAnimationFrames();
    const trace = captureScrollDebug("1");
    const fixture = createScrollportFixture({
      clientHeight: 600,
      initialScrollHeight: 2000,
      initialScrollTop: 1000,
    });
    fixture.host.dataset.testid = "chat-stream";

    const withTestId = document.createElement("div");
    withTestId.setAttribute("data-testid", "composer");
    const withRole = document.createElement("section");
    withRole.setAttribute("role", "region");
    const plain = document.createElement("span");

    let current: Element[] = [];
    const origQueryAll = document.querySelectorAll.bind(document);
    vi.spyOn(document, "querySelectorAll").mockImplementation((selector: string) => {
      if (selector === ":hover") return current as unknown as NodeListOf<Element>;
      return origQueryAll(selector);
    });

    const cases: Array<{ hovered: Element[]; expected: string }> = [
      { hovered: [], expected: "none" },
      { hovered: [withTestId], expected: "div[data-testid=composer]" },
      { hovered: [withRole], expected: "section[role=region]" },
      { hovered: [plain], expected: "span" },
    ];

    fixture.motion.notifyLayoutMutated();
    frames.flush(1, 16);

    for (const { hovered, expected } of cases) {
      current = hovered;
      fixture.setNaturalScrollHeight(1931, { notify: false });
      fixture.motion.notifyLayoutMutated();
      frames.flush(1, 16);
      fixture.setNaturalScrollHeight(2000, { notify: false });
      fixture.motion.notifyLayoutMutated();
      frames.flush(1, 16);
      expect(trace.ofEvent("natural-height-transient").at(-1)?.fields.hovered).toBe(expected);
    }
  });
});
