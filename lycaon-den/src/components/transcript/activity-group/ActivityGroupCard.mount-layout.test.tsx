import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render } from "@solidjs/testing-library";
import { For, createRoot } from "solid-js";
import type { ActivityGroupItem, ActivityGroupSection } from "../../../chat/transcript/projection/transcript-item-model.ts";
import type { FileEditFold } from "../../../chat/file-edit/file-edit-fold.ts";
import {
  TranscriptViewportProvider,
  createTranscriptViewportController,
} from "../../../chat/stream/transcript-viewport.tsx";
import { resetSharedResizeObserverForTests } from "../../../layout/shared-resize-observer.ts";
import { bindScrollportMotion, unbindScrollportMotion } from "../../../platform/scrolling/scrollport-motion.ts";
import { fileEditPreviewFixture } from "../../../test/file-edit-fixture.ts";
import { ActivityGroupCard } from "./ActivityGroupCard.tsx";

const ALL_SECTIONS: readonly ActivityGroupSection[] = ["activities", "approvals", "files"];

function createPrng(seed: number): () => number {
  let state = seed >>> 0;
  return () => {
    state = (state + 0x6d2b79f5) >>> 0;
    let t = Math.imul(state ^ (state >>> 15), 1 | state);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function randInt(rng: () => number, min: number, max: number): number {
  return min + Math.floor(rng() * (max - min + 1));
}

function sampleSections(rng: () => number): ActivityGroupSection[] {
  const pool = [...ALL_SECTIONS];
  for (let i = pool.length - 1; i > 0; i--) {
    const j = randInt(rng, 0, i);
    const tmp = pool[i]!;
    pool[i] = pool[j]!;
    pool[j] = tmp;
  }
  const count = randInt(rng, 1, pool.length);
  return pool.slice(0, count);
}

function buildGeneratedCard(index: number, sectionOrder: ActivityGroupSection[]): ActivityGroupItem {
  const key = `gen-group-${index}`;
  const toolCallId = `tc-${index}`;
  const preview = fileEditPreviewFixture({
    path: `file_${index}.ts`,
    before: "a\n",
    after: "b\n",
  });
  const fold: FileEditFold = {
    path: preview.path,
    key: `${key}\0${preview.path}`,
    net: {
      ...preview,
      added: preview.added ?? 1,
      removed: preview.removed ?? 1,
    },
    steps: [
      {
        key: `step-${index}`,
        toolCallId,
        messageId: `msg-${index}`,
        snapshot: preview,
        tool: "write",
      },
    ],
  };

  return {
    kind: "activity_group",
    key,
    sectionOrder,
    headline: `Activity ${index}`,
    anchorMessageId: `msg-${index}`,
    entries: sectionOrder.includes("activities")
      ? [
          {
            kind: "tool",
            part: {
              id: `a-${index}:${toolCallId}`,
              toolCallId,
              assistantMessageId: `a-${index}`,
              messageId: `msg-${index}`,
              tool: "write",
              kind: "write",
              args: { path: preview.path },
              status: "completed",
              output: "ok",
            },
          },
        ]
      : [],
    approvals: sectionOrder.includes("approvals")
      ? [
          {
            kind: "checkpoint",
            key: `ap-${index}`,
            parentMessageId: `msg-${index}`,
            toolCallId,
            meta: {
              checkpoint_id: `cp-${index}`,
              kind: "tool_approval",
              status: "approved",
              tool: "write",
              subject: preview.path,
              grant_title: "Allow once",
            },
          },
        ]
      : [],
    folds: sectionOrder.includes("files") ? [fold] : [],
  };
}

function generateCardBatch(seed: number, explicitCount?: number): ActivityGroupItem[] {
  const rng = createPrng(seed);
  const count = explicitCount ?? randInt(rng, 1, 40);
  const items: ActivityGroupItem[] = [];
  for (let i = 0; i < count; i++) {
    items.push(buildGeneratedCard(i, sampleSections(rng)));
  }
  return items;
}

async function flushMicrotasks(): Promise<void> {
  // Two ticks cover both shared-resize-observer delivery and PR #3232's microtask coalescing.
  await Promise.resolve();
  await Promise.resolve();
}

type FakeObserverHarness = {
  observed: Set<Element>;
  deliver: (targets: Iterable<Element>, width: number, height: number) => void;
};

function installFakeResizeObserver(): FakeObserverHarness {
  const observed = new Set<Element>();
  let activeCallback: ResizeObserverCallback | undefined;

  class FakeResizeObserver implements ResizeObserver {
    constructor(cb: ResizeObserverCallback) {
      activeCallback = cb;
    }
    observe(target: Element): void {
      observed.add(target);
    }
    unobserve(target: Element): void {
      observed.delete(target);
    }
    disconnect(): void {
      observed.clear();
    }
  }

  vi.stubGlobal("ResizeObserver", FakeResizeObserver);

  return {
    observed,
    deliver(targets, width, height) {
      if (!activeCallback) return;
      const entries: ResizeObserverEntry[] = [];
      for (const target of targets) {
        if (!observed.has(target)) continue;
        entries.push({
          target,
          contentRect: {
            width,
            height,
            top: 0,
            left: 0,
            bottom: height,
            right: width,
            x: 0,
            y: 0,
            toJSON: () => ({}),
          },
          borderBoxSize: [{ inlineSize: width, blockSize: height }],
          contentBoxSize: [{ inlineSize: width, blockSize: height }],
          devicePixelContentBoxSize: [{ inlineSize: width, blockSize: height }],
        } as unknown as ResizeObserverEntry);
      }
      if (entries.length > 0) {
        activeCallback(entries, {} as ResizeObserver);
      }
    },
  };
}

function expectedScrollShift(opts: {
  order: readonly ActivityGroupSection[];
  before: ReadonlyMap<ActivityGroupSection, number>;
  after: ReadonlyMap<ActivityGroupSection, number>;
  scrollerTop: number;
  scrollerClientTop: number;
  cardTop: number;
  cardBottom: number;
}): number | null {
  if (opts.order.length <= 1) return null;
  const lineY = opts.scrollerTop + opts.scrollerClientTop;
  const readingOffsetInCard = lineY - opts.cardTop;
  if (!(readingOffsetInCard > 0 && opts.cardBottom > lineY)) return null;
  for (let idx = opts.order.length - 1; idx >= 1; idx--) {
    const section = opts.order[idx]!;
    const before = opts.before.get(section);
    const after = opts.after.get(section);
    if (before === undefined || after === undefined) continue;
    if (before <= readingOffsetInCard) {
      const delta = after - before;
      return delta !== 0 ? delta : null;
    }
  }
  return null;
}

describe("ActivityGroupCard I17 mount layout and observer-seeded baseline", () => {
  afterEach(() => {
    cleanup();
    resetSharedResizeObserverForTests();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it("I17: mounting generated batches of 1 to 40 cards performs zero offsetTop and getBoundingClientRect reads during mount effects", () => {
    const batches: Array<{ seed: number; explicitCount?: number }> = [
      { seed: 101, explicitCount: 1 },
      { seed: 202, explicitCount: 40 },
      { seed: 303 },
      { seed: 404 },
      { seed: 505 },
      { seed: 606 },
      { seed: 707 },
      { seed: 808 },
    ];

    const origOffsetTop = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetTop");
    const origGetRect = Element.prototype.getBoundingClientRect;
    const seenKinds = new Set<ActivityGroupSection>();
    const seenCounts = new Set<number>();

    for (const spec of batches) {
      resetSharedResizeObserverForTests();
      const ro = installFakeResizeObserver();
      const items = generateCardBatch(spec.seed, spec.explicitCount);
      for (const item of items) {
        seenCounts.add(item.sectionOrder.length);
        for (const section of item.sectionOrder) seenKinds.add(section);
      }

      let offsetTopReads = 0;
      let rectReads = 0;

      const scroller = document.createElement("div");
      document.body.appendChild(scroller);
      let disposeController: (() => void) | undefined;
      const controller = createRoot((dispose) => {
        disposeController = dispose;
        return createTranscriptViewportController({ sessionId: () => `s-i17-${spec.seed}` });
      });
      controller.attachStream(scroller);
      controller.stopFollowing();

      Object.defineProperty(HTMLElement.prototype, "offsetTop", {
        configurable: true,
        get() {
          offsetTopReads += 1;
          return origOffsetTop?.get ? origOffsetTop.get.call(this) : 0;
        },
      });
      Element.prototype.getBoundingClientRect = function () {
        rectReads += 1;
        return origGetRect.call(this);
      };

      try {
        const { container } = render(() => (
          <TranscriptViewportProvider value={controller}>
            <For each={items}>
              {(item) => (
                <ActivityGroupCard
                  item={item}
                  messages={[]}
                  sessionId={`s-i17-${spec.seed}`}
                  projectId="p1"
                />
              )}
            </For>
          </TranscriptViewportProvider>
        ));

        expect(offsetTopReads).toBe(0);
        expect(rectReads).toBe(0);

        // Every section element of every card must still be registered with the shared ResizeObserver.
        const sectionNodes = [...container.querySelectorAll<HTMLElement>("[data-activity-group-section]")];
        const expectedSectionCount = items.reduce((sum, item) => sum + item.sectionOrder.length, 0);
        expect(sectionNodes).toHaveLength(expectedSectionCount);
        for (const node of sectionNodes) {
          expect(ro.observed.has(node)).toBe(true);
        }
      } finally {
        if (origOffsetTop) {
          Object.defineProperty(HTMLElement.prototype, "offsetTop", origOffsetTop);
        }
        Element.prototype.getBoundingClientRect = origGetRect;
        cleanup();
        disposeController?.();
        scroller.remove();
        vi.unstubAllGlobals();
      }
    }

    expect(seenKinds).toEqual(new Set(ALL_SECTIONS));
    expect(seenCounts).toEqual(new Set([1, 2, 3]));
  });

  it("after the observer's first delivery, a later section resize while not following produces the same scroll correction as on main", async () => {
    const seeds = [1111, 2222, 3333, 4444];

    for (const seed of seeds) {
      resetSharedResizeObserverForTests();
      const ro = installFakeResizeObserver();
      const rng = createPrng(seed ^ 0x9e3779b9);
      const items = generateCardBatch(seed, seed === 1111 ? 40 : undefined);

      const scroller = document.createElement("div");
      document.body.appendChild(scroller);
      const scrollerTop = 100;
      const scrollerClientTop = 0;
      scroller.getBoundingClientRect = () =>
        ({
          top: scrollerTop,
          bottom: 500,
          left: 0,
          right: 600,
          width: 600,
          height: 400,
          x: 0,
          y: scrollerTop,
          toJSON: () => ({}),
        }) as DOMRect;

      let disposeController: (() => void) | undefined;
      const controller = createRoot((dispose) => {
        disposeController = dispose;
        return createTranscriptViewportController({ sessionId: () => `s-reconcile-${seed}` });
      });
      controller.attachStream(scroller);
      controller.stopFollowing();

      const { container } = render(() => (
        <TranscriptViewportProvider value={controller}>
          <For each={items}>
            {(item) => (
              <ActivityGroupCard
                item={item}
                messages={[]}
                sessionId={`s-reconcile-${seed}`}
                projectId="p1"
              />
            )}
          </For>
        </TranscriptViewportProvider>
      ));

      const shiftSpy = vi.spyOn(controller, "shiftVirtualContent").mockImplementation((d) => d);
      const cardEls = [...container.querySelectorAll<HTMLElement>('[data-testid="activity-group-card"]')];
      expect(cardEls).toHaveLength(items.length);

      type CardState = {
        item: ActivityGroupItem;
        cardEl: HTMLElement;
        cardTop: number;
        cardBottom: number;
        sectionNodes: Map<ActivityGroupSection, HTMLElement>;
        offsets: Map<ActivityGroupSection, number>;
      };

      const states: CardState[] = items.map((item, idx) => {
        const cardEl = cardEls[idx]!;
        // Distribute cards across straddling, above, and below the reading line (lineY = 100).
        const mode = idx % 4;
        const cardTop = mode === 0 ? 20 : mode === 1 ? -10 : mode === 2 ? -400 : 140;
        const cardHeight = 360;
        const cardBottom = cardTop + cardHeight;
        cardEl.getBoundingClientRect = () =>
          ({
            top: cardTop,
            bottom: cardBottom,
            left: 0,
            right: 600,
            width: 600,
            height: cardHeight,
            x: 0,
            y: cardTop,
            toJSON: () => ({}),
          }) as DOMRect;

        const sectionNodes = new Map<ActivityGroupSection, HTMLElement>();
        const offsets = new Map<ActivityGroupSection, number>();
        let cursor = 0;
        for (const section of item.sectionOrder) {
          const el = cardEl.querySelector<HTMLElement>(`[data-activity-group-section="${section}"]`)!;
          sectionNodes.set(section, el);
          offsets.set(section, cursor);
          cursor += randInt(rng, 24, 64);
          Object.defineProperty(el, "offsetTop", {
            configurable: true,
            get: () => offsets.get(section) ?? 0,
          });
        }
        return { item, cardEl, cardTop, cardBottom, sectionNodes, offsets };
      });

      // First observer delivery seeds the baseline without shifting scroll.
      ro.deliver(ro.observed, 600, 40);
      await flushMicrotasks();
      expect(shiftSpy).not.toHaveBeenCalled();

      // Now resize one section in each card and assert the exact scroll shift matches main.
      for (const state of states) {
        shiftSpy.mockClear();
        const before = new Map(state.offsets);
        const order = state.item.sectionOrder;
        const resizedIdx = order.length > 1 ? randInt(rng, 0, order.length - 2) : 0;
        const delta = randInt(rng, 12, 140);
        for (let i = resizedIdx + 1; i < order.length; i++) {
          const sec = order[i]!;
          state.offsets.set(sec, (state.offsets.get(sec) ?? 0) + delta);
        }
        const targetSection = state.sectionNodes.get(order[resizedIdx]!)!;
        ro.deliver([targetSection], 600, 40 + delta);
        await flushMicrotasks();

        const expected = expectedScrollShift({
          order,
          before,
          after: state.offsets,
          scrollerTop,
          scrollerClientTop,
          cardTop: state.cardTop,
          cardBottom: state.cardBottom,
        });

        if (expected === null) {
          expect(shiftSpy).not.toHaveBeenCalled();
        } else {
          expect(shiftSpy).toHaveBeenCalledTimes(1);
          expect(shiftSpy).toHaveBeenCalledWith(expected, expect.any(Number));
        }
      }

      cleanup();
      disposeController?.();
      scroller.remove();
      vi.restoreAllMocks();
      vi.unstubAllGlobals();
    }
  });

  it("shifts scroll by the exact fixed delta of an anchored row above the reading line and ignores growth below it", async () => {
    resetSharedResizeObserverForTests();
    const ro = installFakeResizeObserver();
    const batch = generateCardBatch(777, 12);
    const item = batch.find((entry) => entry.sectionOrder.length >= 3)!;
    expect(item).toBeTruthy();

    const scroller = document.createElement("div");
    document.body.appendChild(scroller);
    const scrollerTop = 100;
    const scrollerClientTop = 1;
    Object.defineProperty(scroller, "clientTop", { configurable: true, get: () => scrollerClientTop });
    scroller.getBoundingClientRect = () =>
      ({
        top: scrollerTop,
        bottom: 700,
        left: 0,
        right: 600,
        width: 600,
        height: 600,
        x: 0,
        y: scrollerTop,
        toJSON: () => ({}),
      }) as DOMRect;

    let disposeController: (() => void) | undefined;
    const controller = createRoot((dispose) => {
      disposeController = dispose;
      return createTranscriptViewportController({ sessionId: () => "sess-fixed-offset" });
    });
    controller.attachStream(scroller);
    controller.stopFollowing();
    const shiftSpy = vi.spyOn(controller, "shiftVirtualContent").mockImplementation((d) => d);

    const { container } = render(() => (
      <TranscriptViewportProvider value={controller}>
        <ActivityGroupCard
          item={item}
          messages={[]}
          sessionId="sess-fixed-offset"
          projectId="p1"
        />
      </TranscriptViewportProvider>
    ));

    const cardEl = container.querySelector<HTMLElement>('[data-testid="activity-group-card"]')!;
    cardEl.getBoundingClientRect = () =>
      ({
        top: 40,
        bottom: 320,
        left: 0,
        right: 600,
        width: 600,
        height: 280,
        x: 0,
        y: 40,
        toJSON: () => ({}),
      }) as DOMRect;

    // Reading line is scrollerTop + scrollerClientTop = 101; card top is 40.
    // Place section[0] at y=40 (above), section[1] at y=101 (exact boundary), section[2+] at y>=200 (below).
    const order = item.sectionOrder;
    const offsets = new Map<ActivityGroupSection, number>();
    const nodes = new Map<ActivityGroupSection, HTMLElement>();
    order.forEach((sec, idx) => {
      const node = cardEl.querySelector<HTMLElement>(`[data-activity-group-section="${sec}"]`)!;
      offsets.set(sec, idx === 0 ? 0 : idx === 1 ? 61 : 160 + (idx - 2) * 40);
      Object.defineProperty(node, "offsetTop", { configurable: true, get: () => offsets.get(sec) ?? 0 });
      nodes.set(sec, node);
    });

    ro.deliver(ro.observed, 600, 40);
    await flushMicrotasks();
    expect(shiftSpy).not.toHaveBeenCalled();

    // Growing section[0] above exact-boundary anchor section[1] by +48px shifts scroll by +48px.
    for (let i = 1; i < order.length; i++) {
      const sec = order[i]!;
      offsets.set(sec, (offsets.get(sec) ?? 0) + 48);
    }
    ro.deliver([nodes.get(order[0]!)!], 600, 88);
    await flushMicrotasks();
    expect(shiftSpy).toHaveBeenCalledTimes(1);
    expect(shiftSpy).toHaveBeenCalledWith(48, expect.any(Number));

    // Growing section[2] below the anchored row does not move the anchored row -> zero shift.
    shiftSpy.mockClear();
    ro.deliver([nodes.get(order[2]!)!], 600, 120);
    await flushMicrotasks();
    expect(shiftSpy).not.toHaveBeenCalled();

    cleanup();
    disposeController?.();
    scroller.remove();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it("updates the real scroller position after an anchored section grows above the reading line", async () => {
    resetSharedResizeObserverForTests();
    const ro = installFakeResizeObserver();
    const batch = generateCardBatch(777, 12);
    const item = batch.find((entry) => entry.sectionOrder.length >= 3)!;
    expect(item).toBeTruthy();

    const host = document.createElement("div");
    const scroller = document.createElement("div");
    const content = document.createElement("div");
    scroller.appendChild(content);
    host.appendChild(scroller);
    document.body.appendChild(host);
    let scrollTopValue = 200;
    Object.defineProperties(scroller, {
      clientTop: { configurable: true, get: () => 1 },
      clientHeight: { configurable: true, get: () => 600 },
      scrollHeight: { configurable: true, get: () => 1600 },
      scrollTop: {
        configurable: true,
        get: () => scrollTopValue,
        set: (value: number) => { scrollTopValue = value; },
      },
    });
    scroller.getBoundingClientRect = () =>
      ({ top: 100, bottom: 700, left: 0, right: 600, width: 600, height: 600, x: 0, y: 100, toJSON: () => ({}) }) as DOMRect;
    scroller.scrollBy = (optionsOrX?: ScrollToOptions | number, y?: number) => {
      const dy = typeof optionsOrX === "number" ? (y ?? 0) : (optionsOrX?.top ?? 0);
      scrollTopValue = Math.max(0, Math.min(1000, scrollTopValue + dy));
    };
    scroller.scrollTo = (optionsOrX?: ScrollToOptions | number, y?: number) => {
      const next = typeof optionsOrX === "number" ? (y ?? 0) : (optionsOrX?.top ?? scrollTopValue);
      scrollTopValue = Math.max(0, Math.min(1000, next));
    };
    bindScrollportMotion(host, scroller, content);

    let disposeController: (() => void) | undefined;
    const controller = createRoot((dispose) => {
      disposeController = dispose;
      return createTranscriptViewportController({ sessionId: () => "sess-real-scroll" });
    });
    controller.attachStream(scroller);
    controller.stopFollowing();

    const { container } = render(() => (
      <TranscriptViewportProvider value={controller}>
        <ActivityGroupCard
          item={item}
          messages={[]}
          sessionId="sess-real-scroll"
          projectId="p1"
        />
      </TranscriptViewportProvider>
    ));

    const cardEl = container.querySelector<HTMLElement>('[data-testid="activity-group-card"]')!;
    cardEl.getBoundingClientRect = () =>
      ({ top: 40, bottom: 320, left: 0, right: 600, width: 600, height: 280, x: 0, y: 40, toJSON: () => ({}) }) as DOMRect;

    const order = item.sectionOrder;
    const offsets = new Map<ActivityGroupSection, number>();
    const nodes = new Map<ActivityGroupSection, HTMLElement>();
    order.forEach((sec, idx) => {
      const node = cardEl.querySelector<HTMLElement>(`[data-activity-group-section="${sec}"]`)!;
      offsets.set(sec, idx === 0 ? 0 : idx === 1 ? 61 : 160 + (idx - 2) * 40);
      Object.defineProperty(node, "offsetTop", { configurable: true, get: () => offsets.get(sec) ?? 0 });
      nodes.set(sec, node);
    });

    ro.deliver(ro.observed, 600, 40);
    await flushMicrotasks();
    expect(scroller.scrollTop).toBe(200);

    for (let i = 1; i < order.length; i++) {
      const sec = order[i]!;
      offsets.set(sec, (offsets.get(sec) ?? 0) + 48);
    }
    ro.deliver([nodes.get(order[0]!)!], 600, 88);
    await flushMicrotasks();
    expect(scroller.scrollTop).toBe(248);

    ro.deliver([nodes.get(order[2]!)!], 600, 120);
    await flushMicrotasks();
    expect(scroller.scrollTop).toBe(248);

    cleanup();
    disposeController?.();
    unbindScrollportMotion(host);
    host.remove();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });
});
