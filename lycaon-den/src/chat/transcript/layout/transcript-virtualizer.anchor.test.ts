// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { describe, expect, it } from "vitest";
import { mockScrollerMotion } from "../../../test/scroll-mock.ts";
import { resolveTranscriptItemAnchor } from "../projection/transcript-item-anchors.ts";
import type { TranscriptItem } from "../projection/transcript-item-model.ts";
import {
  createTranscriptVirtualizer,
  transcriptOffsetForPosition,
  type MeasuredTranscriptVirtualizer,
} from "./transcript-virtualizer.ts";

describe("createTranscriptVirtualizer lost anchor resolution", () => {
  const spanItem = (key: string, entryKeys: string[]): TranscriptItem => ({
    kind: "activity_group",
    key: `activity-group:${key}`,
    sectionOrder: ["activities"],
    approvals: [],
    folds: [],
    headline: "reading",
    entries: entryKeys.map((entry) => ({
      kind: "index_warming",
      key: entry,
      meta: {} as never,
    })),
    anchorMessageId: key,
  });

  it("carries the virtualizer reading anchor and refines open entry offsets from DOM measurements", async () => {
    const el = document.createElement("div");
    Object.defineProperty(el, "clientHeight", { value: 400, configurable: true });
    Object.defineProperty(el, "clientWidth", { value: 400, configurable: true });
    Object.defineProperty(el, "scrollHeight", { value: 100_000, configurable: true });
    Object.defineProperty(el, "scrollTop", { value: 0, writable: true, configurable: true });
    mockScrollerMotion(el);
    document.body.appendChild(el);

    const user = (key: string): TranscriptItem => ({ kind: "user", key, text: key });
    const users = (prefix: string, count: number) =>
      Array.from({ length: count }, (_, i) => user(`${prefix}-${i}`));

    const [items, setItems] = createSignal<TranscriptItem[]>([
      ...users("u", 10),
      spanItem("call-b", ["call-b", "call-c"]),
      ...users("after", 20),
    ]);
    let open = true;
    let measuredDelta: number | undefined;
    const shifts: number[] = [];
    const resolveLostAnchor = (rowKey: string) => {
      const resolved = resolveTranscriptItemAnchor(items(), rowKey, () => open, 42);
      return resolved
        ? { ...resolved, measureOffsetPx: () => measuredDelta }
        : undefined;
    };
    let virtualizer!: MeasuredTranscriptVirtualizer;
    const dispose = createRoot((d) => {
      virtualizer = createTranscriptVirtualizer({
        items,
        scrollElement: () => el,
        resolveLostAnchor,
        rowSizeHint: (item) => (item.kind === "activity_group" ? 200 : undefined),
        revealOffset: () => {},
        shiftContent: (delta) => {
          shifts.push(delta);
          return delta;
        },
        observeElementRect: (_instance, cb) => {
          cb({ width: 400, height: 400 });
          return () => {};
        },
        observeElementOffset: (_instance, cb) => {
          cb(10 * 72 + 12, false);
          return () => {};
        },
      });
      return d;
    });

    try {
      expect(virtualizer.getVirtualItemForOffset(10 * 72 + 12)?.key).toBe("activity-group:call-b");
      // DOM mounts after setOptions with prepended entry height 68px instead of the 42px estimate.
      setItems([
        ...users("x", 2),
        spanItem("call-a", ["call-a", "call-b", "call-c"]),
        ...users("after", 20),
      ]);
      measuredDelta = 68;
      // Solid settles the new range first. The native shift follows in its own microtask.
      flush();
      expect(shifts).toEqual([]);
      await Promise.resolve();

      expect(virtualizer.getVirtualItemForOffset(virtualizer.scrollOffset!)?.key).toBe("activity-group:call-a");
      expect(shifts).toEqual([2 * 72 - 10 * 72 + 68]);

      // When the row is not mounted at microtask time, the pending measurement is discarded
      // rather than carried over to the next row update.
      measuredDelta = undefined;
      setItems([
        ...users("x", 2),
        spanItem("call-0", ["call-0", "call-a", "call-b", "call-c"]),
        ...users("after", 20),
      ]);
      flush();
      await Promise.resolve();
      expect(shifts.at(-1)).toBe(42);
      // A stale runway landing is cleared when a regrouped anchor survives via resolveLostAnchor.
      virtualizer.prepareLanding(0);
      measuredDelta = 90;
      setItems([
        ...users("x", 3),
        spanItem("call-pre", ["call-pre", "call-0", "call-a", "call-b", "call-c"]),
        ...users("after", 20),
      ]);
      flush();
      await Promise.resolve();
      expect(shifts.at(-1)).toBe(72 + 90);

      open = false;
      expect(
        transcriptOffsetForPosition(
          virtualizer,
          { rowKey: "call-b", rowOffsetPx: 12 },
          resolveLostAnchor,
        ),
      ).toBe(3 * 72 + 12);
    } finally {
      dispose();
      el.remove();
    }
  });

  it("does not carry the reader with an anchor row that reorders to the tail", async () => {
    const el = document.createElement("div");
    Object.defineProperty(el, "clientHeight", { value: 400, configurable: true });
    Object.defineProperty(el, "clientWidth", { value: 400, configurable: true });
    Object.defineProperty(el, "scrollHeight", { value: 100_000, configurable: true });
    Object.defineProperty(el, "scrollTop", { value: 0, writable: true, configurable: true });
    mockScrollerMotion(el);
    document.body.appendChild(el);

    const user = (key: string): TranscriptItem => ({ kind: "user", key, text: key });
    const rows = Array.from({ length: 10 }, (_, i) => user(`u-${i}`));
    const [items, setItems] = createSignal<TranscriptItem[]>(rows);
    const shifts: number[] = [];
    let virtualizer!: MeasuredTranscriptVirtualizer;
    const dispose = createRoot((d) => {
      virtualizer = createTranscriptVirtualizer({
        items,
        scrollElement: () => el,
        rowSizeHint: () => 72,
        revealOffset: () => {},
        shiftContent: (delta) => {
          shifts.push(delta);
          return delta;
        },
        observeElementRect: (_instance, cb) => {
          cb({ width: 400, height: 400 });
          return () => {};
        },
        observeElementOffset: (_instance, cb) => {
          cb(0, false);
          return () => {};
        },
      });
      return d;
    });

    try {
      expect(virtualizer.getVirtualItemForOffset(0)?.key).toBe("u-0");
      // Same count, new order: the reader at the top keeps reading the top, not the moved row.
      setItems([...rows.slice(1), rows[0]!]);
      flush();
      await Promise.resolve();
      expect(shifts.filter((delta) => Math.abs(delta) >= 400)).toEqual([]);
      expect(virtualizer.getVirtualItemForOffset(virtualizer.scrollOffset!)?.key).toBe("u-1");
    } finally {
      dispose();
      el.remove();
    }
  });

  it("adjusts scroll offset when rows prepended into the before runway resize above the carried anchor", async () => {
    const el = document.createElement("div");
    Object.defineProperty(el, "clientHeight", { value: 400, configurable: true });
    Object.defineProperty(el, "clientWidth", { value: 400, configurable: true });
    Object.defineProperty(el, "scrollHeight", { value: 100_000, configurable: true });
    Object.defineProperty(el, "scrollTop", { value: 0, writable: true, configurable: true });
    mockScrollerMotion(el);
    document.body.appendChild(el);

    const user = (key: string): TranscriptItem => ({ kind: "user", key, text: key });
    const [items, setItems] = createSignal<TranscriptItem[]>([
      spanItem("call-b", ["call-b", "call-c"]),
      user("after-1"),
    ]);
    const [unloadedBefore, setUnloadedBefore] = createSignal(10);
    const shifts: number[] = [];
    let virtualizer!: MeasuredTranscriptVirtualizer;
    const dispose = createRoot((d) => {
      virtualizer = createTranscriptVirtualizer({
        items,
        scrollElement: () => el,
        unloadedOrds: () => ({ before: unloadedBefore(), after: 0 }),
        resolveLostAnchor: (rowKey) =>
          resolveTranscriptItemAnchor(items(), rowKey, () => true, 42),
        rowSizeHint: (item) => (item.kind === "activity_group" ? 200 : 72),
        revealOffset: () => {},
        shiftContent: (delta) => {
          shifts.push(delta);
          return delta;
        },
        observeElementRect: (_instance, cb) => {
          cb({ width: 400, height: 400 });
          return () => {};
        },
        observeElementOffset: (_instance, cb) => {
          cb(100, false);
          return () => {};
        },
      });
      return d;
    });

    try {
      expect(virtualizer.getVirtualItemForOffset(100)?.key).toBe("activity-group:call-b");
      setUnloadedBefore(0);
      setItems([
        user("prepended-0"),
        user("prepended-1"),
        spanItem("call-a", ["call-a", "call-b", "call-c"]),
        user("after-1"),
      ]);
      flush();
      await Promise.resolve();
      expect(shifts).toHaveLength(1);
      // This measurement is delivered after the initial runway carry has landed.
      virtualizer.resizeItems([
        { index: 0, size: 60 },
        { index: 1, size: 64 },
      ]);
      expect(shifts).toHaveLength(2);
      expect(shifts.at(-1)).toBe(-20);
    } finally {
      dispose();
      el.remove();
    }
  });

  it("clearLanding restores row-change anchor balancing on the real virtualizer", async () => {
    const el = document.createElement("div");
    Object.defineProperty(el, "clientHeight", { value: 400, configurable: true });
    Object.defineProperty(el, "clientWidth", { value: 400, configurable: true });
    Object.defineProperty(el, "scrollHeight", { value: 100_000, configurable: true });
    Object.defineProperty(el, "scrollTop", { value: 0, writable: true, configurable: true });
    mockScrollerMotion(el);
    document.body.appendChild(el);

    const user = (key: string): TranscriptItem => ({ kind: "user", key, text: key });
    const users = (prefix: string, count: number) =>
      Array.from({ length: count }, (_, i) => user(`${prefix}-${i}`));

    const [items, setItems] = createSignal<TranscriptItem[]>([
      ...users("u", 10),
      ...users("after", 20),
    ]);
    const shifts: number[] = [];
    let virtualizer!: MeasuredTranscriptVirtualizer;
    const dispose = createRoot((d) => {
      virtualizer = createTranscriptVirtualizer({
        items,
        scrollElement: () => el,
        revealOffset: () => {},
        shiftContent: (delta) => {
          shifts.push(delta);
          return delta;
        },
        observeElementRect: (_instance, cb) => {
          cb({ width: 400, height: 400 });
          return () => {};
        },
        observeElementOffset: (_instance, cb) => {
          cb(10 * 72 + 12, false);
          return () => {};
        },
      });
      return d;
    });

    try {
      expect(virtualizer.getVirtualItemForOffset(virtualizer.scrollOffset!)?.key).toBe("after-0");

      // Without clearLanding, a stale prepared landing suppresses row-change balancing
      // and the reading position moves off after-0 when content is inserted above.
      virtualizer.prepareLanding(0);
      setItems([
        user("above-1"),
        ...users("u", 10),
        ...users("after", 20),
      ]);
      flush();
      await Promise.resolve();
      expect(shifts).toEqual([]);
      expect(virtualizer.getVirtualItemForOffset(virtualizer.scrollOffset!)?.key).not.toBe("after-0");

      // After clearLanding, inserting content above is balanced and the reading anchor stays put.
      const anchorKey = virtualizer.getVirtualItemForOffset(virtualizer.scrollOffset!)?.key;
      virtualizer.prepareLanding(0);
      virtualizer.clearLanding();
      setItems([
        user("above-0"),
        user("above-1"),
        ...users("u", 10),
        ...users("after", 20),
      ]);
      flush();
      await Promise.resolve();
      expect(shifts).toEqual([72]);
      expect(virtualizer.getVirtualItemForOffset(virtualizer.scrollOffset!)?.key).toBe(anchorKey);
    } finally {
      dispose();
      el.remove();
    }
  });
});
