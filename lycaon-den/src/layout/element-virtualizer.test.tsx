import { createEffect, createRoot, createSignal, flush } from "solid-js";
import { expect, it, vi } from "vitest";
import { createElementVirtualizer } from "./element-virtualizer.ts";

it("publishes core measurements and transfers ownership of scroll observers", () => {
  const firstHost = document.createElement("div");
  const nextHost = document.createElement("div");
  Object.defineProperties(firstHost, { scrollHeight: { value: 215 }, clientHeight: { value: 40 } });
  const stopRect = vi.fn();
  const stopOffset = vi.fn();
  const scrollTo = vi.fn();
  const onChange = vi.fn();
  const [host, setHost] = createSignal(firstHost);
  const [count, setCount] = createSignal(10);
  const previousObservers = new Map<Element, (offset: number, scrolling: boolean) => void>();

  const { virtualizer, dispose } = createRoot((dispose) => ({
    dispose,
    virtualizer: createElementVirtualizer<HTMLDivElement, HTMLDivElement>({
      get count() { return count(); },
      getScrollElement: host,
      estimateSize: () => 20,
      getItemKey: (index) => `row-${index}`,
      overscan: 0,
      scrollToFn: scrollTo,
      onChange,
      observeElementRect: (instance, receive) => {
        const element = instance.scrollElement!;
        receive({ width: 80, height: 40 });
        return () => stopRect(element);
      },
      observeElementOffset: (instance, receive) => {
        const element = instance.scrollElement!;
        previousObservers.set(element, receive);
        return () => {
          previousObservers.delete(element);
          stopOffset(element);
        };
      },
    }),
  }));

  try {
    const firstItem = virtualizer.getVirtualItems()[0];
    expect(firstItem?.key).toBe("row-0");
    expect(virtualizer.getTotalSize()).toBe(200);
    const observeSize = vi.fn();
    const disposeSize = createRoot((dispose) => {
      createEffect(() => firstItem?.size, observeSize);
      return dispose;
    });
    try {
      flush();
      expect(observeSize).toHaveBeenLastCalledWith(20, undefined);
      virtualizer.resizeItem(0, 35);
      expect(firstItem?.size).toBe(35);
      expect(virtualizer.getVirtualItems()[0]).toBe(firstItem);
      flush();
      expect(observeSize).toHaveBeenLastCalledWith(35, 20);
    } finally {
      disposeSize();
    }
    expect(virtualizer.getTotalSize()).toBe(215);

    previousObservers.get(firstHost)!(38, true);
    expect(virtualizer.getVirtualItems()[0]?.key).toBe("row-1");
    expect(onChange).toHaveBeenLastCalledWith(expect.anything(), true);
    setCount(9);
    flush();
    expect(virtualizer.getTotalSize()).toBe(195);
    scrollTo.mockClear();
    virtualizer.scrollToIndex(7, { align: "start" });
    expect(scrollTo).toHaveBeenLastCalledWith(155, expect.anything(), expect.anything());

    setHost(nextHost);
    flush();
    expect(stopRect.mock.calls).toEqual([[firstHost]]);
    expect(stopOffset.mock.calls).toEqual([[firstHost]]);
    expect([...previousObservers.keys()]).toEqual([nextHost]);
  } finally {
    dispose();
  }
  expect(stopRect.mock.calls).toEqual([[firstHost], [nextHost]]);
  expect(stopOffset.mock.calls).toEqual([[firstHost], [nextHost]]);
  expect(previousObservers.size).toBe(0);
});
