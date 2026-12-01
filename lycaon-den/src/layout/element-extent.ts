import {
  createMemo,
  createRenderEffect,
  createSignal,
  type Accessor,
} from "solid-js";
import { observeSharedContentBox } from "./shared-resize-observer.ts";
/** Observed content-box extent of one element, in CSS pixels. */
export type ElementExtent = {
  width: Accessor<number | undefined>;
  height: Accessor<number | undefined>;
};

/** Tracks a content box without triggering layout reads on demand. */
export function observeElementExtent(
  element: Accessor<HTMLElement | undefined>,
): ElementExtent {
  // Rebinding the DOM observer also clears or initializes its published box.
  const [box, setBox] = createSignal<{ width: number; height: number } | undefined>(
    undefined,
    { ownedWrite: true },
  );

  createRenderEffect(element, (el) => {
    setBox(undefined);
    if (!el) return;
    if (typeof ResizeObserver === "undefined") {
      setBox({ width: el.clientWidth, height: el.clientHeight });
      return;
    }
    return observeSharedContentBox(el, setBox);
  });

  return { width: createMemo(() => box()?.width), height: createMemo(() => box()?.height) };
}
