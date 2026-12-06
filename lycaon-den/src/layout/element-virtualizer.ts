import {
  Virtualizer,
  elementScroll,
  observeElementOffset,
  observeElementRect,
  type VirtualItem,
  type VirtualizerOptions,
} from "@tanstack/virtual-core";
import { createMemo, createRenderEffect, createSignal, onCleanup, untrack } from "solid-js";

type ElementOptions<ScrollElement extends Element, ItemElement extends Element> =
  Omit<VirtualizerOptions<ScrollElement, ItemElement>, "observeElementRect" | "observeElementOffset" | "scrollToFn"> &
  Partial<Pick<VirtualizerOptions<ScrollElement, ItemElement>, "observeElementRect" | "observeElementOffset" | "scrollToFn">>;

export function createElementVirtualizer<ScrollElement extends Element, ItemElement extends Element>(
  options: ElementOptions<ScrollElement, ItemElement>,
): Virtualizer<ScrollElement, ItemElement> {
  const readOptions = () => {
    const scrollElement = options.getScrollElement();
    return {
      ...options,
      getScrollElement: () => scrollElement,
      observeElementRect: options.observeElementRect ?? observeElementRect,
      observeElementOffset: options.observeElementOffset ?? observeElementOffset,
      scrollToFn: options.scrollToFn ?? elementScroll,
    };
  };
  const core = new Virtualizer<ScrollElement, ItemElement>(untrack(readOptions));
  // Observer delivery can enter through a render effect when the viewport first binds.
  const [rangeRevision, setRangeRevision] = createSignal(0, { ownedWrite: true });
  const retainItem = (initial: VirtualItem) => {
    const read = () => {
      rangeRevision();
      return retained.current;
    };
    const retained = {
      current: initial,
      view: {
        key: initial.key,
        get index() { return read().index; },
        get start() { return read().start; },
        get end() { return read().end; },
        get size() { return read().size; },
        get lane() { return read().lane; },
      },
    };
    return retained;
  };
  let retainedItems = new Map<VirtualItem["key"], ReturnType<typeof retainItem>>();
  let source: VirtualItem[] | undefined;
  let visibleItems: VirtualItem[] = [];
  const updateVisibleItems = () => {
    const next = core.getVirtualItems();
    if (next !== source) {
      const retained = new Map<VirtualItem["key"], ReturnType<typeof retainItem>>();
      visibleItems = next.map(item => {
        const entry = retainedItems.get(item.key) ?? retainItem(item);
        entry.current = item;
        retained.set(item.key, entry);
        return entry.view;
      });
      retainedItems = retained;
      source = next;
    }
    return visibleItems;
  };
  const publishRange = () => {
    // Held descriptors see the new geometry in this turn. Layout consumers
    // invalidate through the revision, and TanStack keeps its own measurements.
    updateVisibleItems();
    setRangeRevision(revision => revision + 1);
  };

  let syncing = false;
  let mounted = false;
  let syncOptions: () => ReturnType<typeof readOptions> = readOptions;

  // Scroll correction reads the measured extent immediately.
  const reactiveItems = () => {
    syncOptions();
    rangeRevision();
    return updateVisibleItems();
  };
  const reactiveTotalSize = () => {
    syncOptions();
    rangeRevision();
    return core.getTotalSize();
  };
  const virtualizer = new Proxy(core, {
    get(target, property) {
      if (property === "getVirtualItems") return reactiveItems;
      if (property === "getTotalSize") return reactiveTotalSize;
      return Reflect.get(target, property);
    },
  });

  const applyOptions = (current: ReturnType<typeof readOptions>) => {
    syncing = true;
    try {
      untrack(() => {
        // The transcript wraps this method to carry its anchor across option changes.
        virtualizer.setOptions({
          ...current,
          onChange(instance, sync) {
            instance._willUpdate();
            if (!syncing) publishRange();
            current.onChange?.(instance, sync);
          },
        });
        core._willUpdate();
        updateVisibleItems();
      });
    } finally {
      syncing = false;
    }
  };

  syncOptions = createMemo(() => {
    const current = readOptions();
    if (mounted) applyOptions(current);
    return current;
  });

  onCleanup(core._didMount());

  // Apply initial options after callers finish wrapping `virtualizer.setOptions`,
  // and keep observers bound when no memo currently reads the virtual range.
  createRenderEffect(syncOptions, (current) => {
    if (!mounted) {
      mounted = true;
      applyOptions(current);
    }
  });

  return virtualizer;
}
