import {
  Virtualizer,
  elementScroll,
  observeElementOffset,
  observeElementRect,
  type VirtualizerOptions,
} from "@tanstack/virtual-core";
import { createComputed, createSignal, onCleanup, onMount } from "solid-js";
import { createStore, reconcile } from "solid-js/store";

type ElementOptions<ScrollElement extends Element, ItemElement extends Element> =
  Omit<VirtualizerOptions<ScrollElement, ItemElement>, "observeElementRect" | "observeElementOffset" | "scrollToFn"> &
  Partial<Pick<VirtualizerOptions<ScrollElement, ItemElement>, "observeElementRect" | "observeElementOffset" | "scrollToFn">>;

export function createElementVirtualizer<ScrollElement extends Element, ItemElement extends Element>(
  options: ElementOptions<ScrollElement, ItemElement>,
): Virtualizer<ScrollElement, ItemElement> {
  const readOptions = () => ({
    ...options,
    observeElementRect: options.observeElementRect ?? observeElementRect,
    observeElementOffset: options.observeElementOffset ?? observeElementOffset,
    scrollToFn: options.scrollToFn ?? elementScroll,
  });
  const core = new Virtualizer<ScrollElement, ItemElement>(readOptions());
  const [items, setItems] = createStore(core.getVirtualItems());
  const [totalSize, setTotalSize] = createSignal(core.getTotalSize());
  const publishRange = () => {
    setItems(reconcile(core.getVirtualItems(), { key: "index" }));
    setTotalSize(core.getTotalSize());
  };

  // Keep core calculations on raw measurements and expose reactive reads to Den.
  const virtualizer = new Proxy(core, {
    get(target, property) {
      if (property === "getVirtualItems") return () => items;
      if (property === "getTotalSize") return totalSize;
      return Reflect.get(target, property);
    },
  });

  onMount(() => {
    const dispose = core._didMount();
    core._willUpdate();
    onCleanup(dispose);
  });

  createComputed(() => {
    // The transcript wraps this method to carry its anchor across option changes.
    virtualizer.setOptions({
      ...readOptions(),
      onChange(instance, sync) {
        instance._willUpdate();
        publishRange();
        options.onChange?.(instance, sync);
      },
    });
    core._willUpdate();
    publishRange();
  });

  return virtualizer;
}
