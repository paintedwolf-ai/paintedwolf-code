import { observeTranscriptScrollOffset } from "../../chat/transcript/layout/transcript-virtualizer.ts";
import { Show, createEffect, createMemo, createSignal, onCleanup, onSettled, untrack } from "solid-js";
import type { JSX } from "@solidjs/web";
import { defaultRangeExtractor, observeElementRect, type Range } from "@tanstack/virtual-core";
import { createElementVirtualizer } from "../../layout/element-virtualizer.ts";
import { KeyedIndex } from "../keyed-index.tsx";
import { scrollportMotionForViewport } from "../../platform/scrolling/scrollport-motion.ts";
import { Scrollport } from "./Scrollport.tsx";
import { bindVirtualListFind, type VirtualListMatch, type VirtualListSearchResult } from "../../find/virtual-list-find.ts";
import { registerFindRevealHost } from "../../find/find-reveal.ts";
import { observeSharedContentBox } from "../../layout/shared-resize-observer.ts";
import { TRANSCRIPT_DISCLOSURE_LAYOUT_EVENT } from "../../chat/transcript/presentation/transcript-disclosure-shell.ts";

/** Where the reader was within the list: a row's top, or the list's end when below every row. */
type ReadingAnchor = { key: string; top: number } | { end: number };

function sameKeys(left: readonly string[], right: readonly string[]): boolean {
  return left.length === right.length && left.every((key, index) => key === right[index]);
}

/** Large lists scroll with an enclosing viewport or own a bounded scroll area. */
export function VirtualCardList<T>(props: {
  items: readonly T[];
  keyOf: (item: T) => string;
  children: (item: () => T) => JSX.Element;
  label: string;
  scroll?: "self" | "ancestor";
  /** Estimated height until a row is measured. */
  estimateSize?: number | ((item: T) => number);
  /** Reports each row measurement after layout. */
  onMeasure?: (item: T, element: HTMLElement) => void;
  threshold?: number;
  /** Rows kept mounted beyond the viewport; lower it when a row is expensive. */
  overscan?: number;
  /**
   * With `scroll="ancestor"`, rows added or removed above the reader keep what they are
   * reading in place. Each item renders one root element.
   */
  keepReadingPosition?: boolean;
  pinnedKeys?: readonly string[];
  /** Items with their own Find provider stay mounted. */
  externalFind?: (item: T) => boolean;
  onReveal?: (reveal: ((key: string) => void) | undefined) => void;
  corpus?: (item: T) => string;
  search?: (item: T, query: string, sensitive: boolean, signal: AbortSignal) => Promise<VirtualListSearchResult>;
  onFindReveal?: (item: T, match: VirtualListMatch) => void;
}) {
  const [host, setHost] = createSignal<HTMLDivElement | undefined>(undefined, { ownedWrite: true });
  const [flowHost, setFlowHost] = createSignal<HTMLDivElement | undefined>(undefined, { ownedWrite: true });
  const [focusedKey, setFocusedKey] = createSignal<string>();
  const [scrollHost, setScrollHost] = createSignal<HTMLElement>();
  const [origin, setOrigin] = createSignal(0, { ownedWrite: true });
  const scrollsAncestor = () => props.scroll === "ancestor";
  const measureOriginFor = (element: HTMLElement, scroller: HTMLElement) => {
    if (!element.getClientRects().length) return;
    const top = scroller === document.scrollingElement ? 0 : scroller.getBoundingClientRect().top + scroller.clientTop;
    const next = element.getBoundingClientRect().top - top + scroller.scrollTop;
    if (next !== origin()) setOrigin(next);
  };
  const measureOrigin = () => untrack(() => {
    const element = host(), scroller = scrollHost();
    if (element && scroller && scrollsAncestor()) measureOriginFor(element, scroller);
  });
  const large = () => props.items.length > (props.threshold ?? (scrollsAncestor() ? 60 : 12));
  const keepsReadingPosition = () => scrollsAncestor() && props.keepReadingPosition === true;
  const keys = createMemo(() => props.items.map(props.keyOf), { equals: sameKeys });
  const estimates = createMemo(() => {
    const estimate = props.estimateSize;
    return typeof estimate === "function" ? props.items.map(estimate) : undefined;
  });
  // A new key function refreshes estimates without discarding measured heights.
  const getItemKey = createMemo(() => {
    const current = keys();
    void estimates();
    return (index: number) => {
      const key = current[index];
      if (key === undefined) throw new Error("Virtual row index is outside the current list.");
      return key;
    };
  });
  const rangeExtractor = createMemo(() => {
    const pinned=new Set([...(props.pinnedKeys ?? []),focusedKey()]);
    const indices=props.items.flatMap((item,index)=>pinned.has(props.keyOf(item)) || props.externalFind?.(item) ? [index] : []);
    return (range: Range) => [...new Set([...defaultRangeExtractor(range),...indices])].sort((a,b)=>a-b);
  });
  let deliverScrollOffset: (() => void) | undefined;
  const virtualizer = createElementVirtualizer<HTMLElement, Element>({
    get count() { return large() ? props.items.length : 0; },
    getScrollElement: () => scrollHost() ?? null,
    get scrollMargin() { return origin(); },
    initialOffset: () => scrollHost()?.scrollTop ?? 0,
    estimateSize: index => {
      const estimate = props.estimateSize;
      return typeof estimate === "function" ? estimates()?.[index] ?? 48 : estimate ?? 48;
    },
    observeElementOffset: (instance, update) => {
      if (instance.scrollElement === document.scrollingElement) {
        const scroller = instance.scrollElement;
        const deliver = () => { measureOrigin(); update(scroller?.scrollTop ?? 0, false); };
        window.addEventListener("scroll", deliver, { passive: true });
        deliver();
        return () => window.removeEventListener("scroll", deliver);
      }
      const scroller = instance.scrollElement;
      deliverScrollOffset = () => {
        if (!scroller) return;
        measureOrigin(); update(scrollportMotionForViewport(scroller)?.offsetY() ?? scroller.scrollTop, false);
      };
      const stop = observeTranscriptScrollOffset(instance, (offset, scrolling) => {
        measureOrigin(); update(offset, scrolling);
      });
      return () => { deliverScrollOffset = undefined; stop(); };
    },
    get getItemKey() { return getItemKey(); },
    get initialRect() {
      const el = scrollHost();
      return {
        height: el?.clientHeight || (typeof window !== "undefined" ? window.innerHeight : 800),
        width: el?.clientWidth || (typeof window !== "undefined" ? window.innerWidth : 640),
      };
    },
    observeElementRect: (instance, update) => {
      const deliver = (rect: { width: number; height: number }) => {
        if (rect.width > 0 && rect.height > 0) update(rect);
      };
      if (instance.scrollElement === document.scrollingElement) {
        const onResize = () => deliver({ width: window.innerWidth, height: window.innerHeight });
        window.addEventListener("resize", onResize);
        onResize();
        return () => window.removeEventListener("resize", onResize);
      }
      if (instance.scrollElement && instance.scrollElement.clientHeight > 0 && instance.scrollElement.clientWidth > 0) {
        deliver({
          width: instance.scrollElement.clientWidth,
          height: instance.scrollElement.clientHeight,
        });
      }
      return observeElementRect(instance, deliver);
    },
    get overscan() { return props.overscan ?? (scrollsAncestor() ? 12 : 6); },
    get rangeExtractor() { return rangeExtractor(); },
    scrollToFn: (offset, options) => {
      const scroller = scrollHost();
      const writer = scroller ? scrollportMotionForViewport(scroller) : undefined;
      const adjustments = options.adjustments;
      // Height changes above the reader shift the reading position.
      if (writer && adjustments !== undefined) writer.commitShift(adjustments, offset, "layout_compensation");
      else if (writer && options.behavior === "smooth") void writer.revealOffset(offset);
      else if (writer) writer.commit(offset, "reveal");
      else scroller?.scrollTo({ top: offset + (adjustments ?? 0) });
    },
  });
  const valueByKey = createMemo(() => {
    const map = new Map<string, { value: T }>();
    for (const item of props.items) map.set(props.keyOf(item), { value: item });
    return map;
  });
  const rows = createMemo(() =>
    virtualizer.getVirtualItems().map(item => ({ key: String(item.key), item })),
  );
  bindVirtualListFind({ items: () => props.items, host, enabled: () => large() && Boolean(props.corpus || props.search),
    ownsCorpus: () => !props.externalFind,
    corpus: props.corpus, search: props.search,
    reveal: (index, match) => {
      virtualizer.scrollToIndex(index, { align: "center" });
      queueMicrotask(() => { const item = props.items[index]; if (item) props.onFindReveal?.(item, match); });
    },
  });
  onSettled(() => untrack(() => {
    props.onReveal?.(key => {
      const index = props.items.findIndex(item => props.keyOf(item) === key);
      if (index >= 0 && large()) virtualizer.scrollToIndex(index, { align: "center" });
    });
    return () => untrack(() => props.onReveal?.(undefined));
  }));
  // The mounted rows in document order: virtual rows carry their key, flow rows follow `shown`.
  const rowElements = (shown: readonly string[]): { key: string; element: HTMLElement }[] => {
    const flow = flowHost();
    if (!flow) {
      // Rows sit directly in the extent box; nested lists keep their own rows.
      return [...(host()?.firstElementChild?.children ?? [])].flatMap(element => {
        const key = element instanceof HTMLElement ? element.dataset.virtualKey : undefined;
        return key === undefined ? [] : [{ key, element: element as HTMLElement }];
      });
    }
    return [...flow.children].flatMap((element, index) => {
      const key = shown[index];
      return element instanceof HTMLElement && key !== undefined ? [{ key, element }] : [];
    });
  };
  const readingLine = (scroller: HTMLElement) => scroller.getBoundingClientRect().top + scroller.clientTop;
  const listEnd = (): number | undefined => {
    const flow = flowHost();
    if (!flow) return host()?.getBoundingClientRect().bottom;
    const last = flow.lastElementChild;
    return last ? last.getBoundingClientRect().bottom : undefined;
  };
  const captureReadingAnchor = (shown: readonly string[]): ReadingAnchor | undefined => {
    const scroller = scrollHost();
    if (!scroller) return undefined;
    const line = readingLine(scroller);
    const rows = rowElements(shown);
    const first = rows[0];
    // A reader above the list sees nothing move when rows change beneath them.
    if (!first || (first.key === shown[0] && first.element.getBoundingClientRect().top >= line)) return undefined;
    for (const row of rows) {
      const box = row.element.getBoundingClientRect();
      if (box.bottom > line) return { key: row.key, top: box.top - line };
    }
    const end = listEnd();
    return end === undefined ? undefined : { end: end - line };
  };
  const anchoredTop = (anchor: ReadingAnchor, scroller: HTMLElement, line: number): number | undefined => {
    if ("end" in anchor) {
      const end = listEnd();
      return end === undefined ? undefined : end - line;
    }
    const mounted = rowElements(keys()).find(row => row.key === anchor.key);
    if (mounted) return mounted.element.getBoundingClientRect().top - line;
    if (!large()) return undefined;
    // The new range no longer mounts the row; its measured start still places it.
    const index = keys().indexOf(anchor.key);
    virtualizer.getTotalSize();
    const item = virtualizer.measurementsCache[index];
    const offset = scrollportMotionForViewport(scroller)?.offsetY() ?? scroller.scrollTop;
    return item ? item.start - offset : undefined;
  };
  createEffect<{ shown: readonly string[]; anchor?: ReadingAnchor }>((previous) => ({
    shown: keys(),
    // The compute phase still sees the rows from the previous render.
    anchor: previous && untrack(() => keepsReadingPosition() ? captureReadingAnchor(previous.shown) : undefined),
  }), ({ anchor }) => {
    if (!anchor) return;
    let active = true;
    const apply = () => {
      if (!active) return false;
      const scroller = scrollHost();
      if (!scroller) return false;
      const top = anchoredTop(anchor, scroller, readingLine(scroller));
      const before = "end" in anchor ? anchor.end : anchor.top;
      if (top === undefined || Math.abs(top - before) < 0.5) return false;
      const motion = scrollportMotionForViewport(scroller);
      if (motion) motion.shiftContent(top - before, motion.offsetY());
      else scroller.scrollTop += top - before;
      // Mount the range at the carried offset before the frame paints.
      deliverScrollOffset?.();
      return true;
    };
    if (!untrack(apply)) {
      queueMicrotask(() => untrack(apply));
    }
    return () => { active = false; };
  });
  createEffect(() => ({ element: host(), ancestor: scrollsAncestor() }), ({ element, ancestor }) => {
    if (!element) { setScrollHost(undefined); return; }
    if (!ancestor) {
      setScrollHost(element);
      return;
    }
    let scroller = element.parentElement;
    while (scroller && !/(auto|scroll)/.test(getComputedStyle(scroller).overflowY)) scroller = scroller.parentElement;
    const viewport = scroller ?? document.scrollingElement as HTMLElement | null;
    setScrollHost(viewport ?? undefined);
    if (!viewport) return;
    let active = true;
    const measure = () => untrack(() => {
      if (active) measureOriginFor(element, viewport);
    });
    measure();
    const cleanups: (() => void)[] = [];
    for (let parent: HTMLElement | null = element; parent; parent = parent.parentElement) {
      cleanups.push(observeSharedContentBox(parent, measure));
      parent.addEventListener("toggle", measure);
      parent.addEventListener(TRANSCRIPT_DISCLOSURE_LAYOUT_EVENT, measure);
      const observed = parent;
      cleanups.push(() => {
        observed.removeEventListener("toggle", measure);
        observed.removeEventListener(TRANSCRIPT_DISCLOSURE_LAYOUT_EVENT, measure);
      });
      if (parent === viewport) break;
    }
    queueMicrotask(measure);
    const frame = requestAnimationFrame(measure);
    return () => {
      active = false;
      cancelAnimationFrame(frame);
      for (const stop of cleanups) stop();
    };
  });
  const createHostRef = (flow = false) => {
    let attached: HTMLDivElement | undefined;
    onCleanup(() => {
      if (!attached) return;
      setHost(current => current === attached ? undefined : current);
      if (flow) setFlowHost(current => current === attached ? undefined : current);
    });
    return (element: HTMLDivElement) => {
      attached = element;
      setHost(element);
      if (flow) setFlowHost(element);
    };
  };
  const flowRows = () => <KeyedIndex each={props.items} keyOf={props.keyOf}>{props.children}</KeyedIndex>;
  const VirtualRow = (rowProps: { row: () => ReturnType<typeof rows>[number] }) => {
    const row = rowProps.row;
    const key = untrack(() => row().key);
    const initial = untrack(() => valueByKey().get(key));
    if (!initial) return null;
    // Position updates leave the row's content memo unchanged.
    const value = createMemo<T>(previous => {
      const entry = valueByKey().get(key);
      if (entry) return entry.value;
      return previous === undefined ? initial.value : previous;
    });
    let element: HTMLDivElement | undefined;
    onSettled(() => {
      const mounted = element;
      if (!mounted) return;
      const stop = observeSharedContentBox(mounted, box => {
        const height = box.borderHeight ?? box.height;
        if (height > 0) {
          virtualizer.resizeItem(row().item.index, height);
          props.onMeasure?.(value(), mounted);
        }
      });
      const unregister = untrack(() => props.externalFind && !props.externalFind(value())
        ? registerFindRevealHost({
          id: `virtual-row:${crypto.randomUUID()}`, hostEl: () => mounted, ownsCorpus: true,
          isCollapsed: () => false, revealForFind: () => () => {}, remoteMatches: () => [],
        })
        : undefined);
      return () => { stop(); unregister?.(); };
    });
    return <div
      data-index={row().item.index}
      data-virtual-key={row().key}
      onFocusIn={() => setFocusedKey(row().key)}
      onFocusOut={event => { if (!event.currentTarget.contains(event.relatedTarget as Node | null)) setFocusedKey(undefined); }}
      ref={mounted => { element = mounted; }}
      style={{ position: "absolute", top: "0", width: "100%", transform: `translateY(${row().item.start - origin()}px)` }}>
      {props.children(value)}
    </div>;
  };
  const renderedRows = () => (
    <KeyedIndex each={rows()} keyOf={row => row.key}>{row => <VirtualRow row={row} />}</KeyedIndex>
  );
  const extentStyle = () => ({ height: `${virtualizer.getTotalSize()}px`, position: "relative" as const });
  const AnchoredFlow = () => {
    const track = createHostRef(true);
    return <div ref={track} style={{ display: "contents" }}>{flowRows()}</div>;
  };
  const BoundedScrollport = () => {
    const track = createHostRef();
    return <Scrollport style={{ height: "min(26rem, 50vh)" }} viewportRef={track}
      viewport={{ "aria-label": props.label, tabindex: 0, "data-testid": "virtual-card-list", style: { "overflow-anchor": "none" } }}
      content={{ get style() { return extentStyle(); } }}>
      {renderedRows()}
    </Scrollport>;
  };
  const AncestorList = () => {
    const track = createHostRef();
    return <div ref={track} aria-label={props.label} data-testid="virtual-card-list"
      style={{ "overflow-anchor": "none", position: "relative" }}>
      <div style={extentStyle()}>{renderedRows()}</div>
    </div>;
  };
  return <Show when={large()} fallback={
    <Show when={keepsReadingPosition()} fallback={flowRows()}>
      <AnchoredFlow />
    </Show>
  }>
    <Show when={scrollsAncestor()} fallback={<BoundedScrollport />}>
      <AncestorList />
    </Show>
  </Show>;
}
