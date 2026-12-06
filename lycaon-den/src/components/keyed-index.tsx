import { For, createMemo } from "solid-js";
import type { JSX } from "@solidjs/web";

/** Rows retain their identity across reorders while their keys remain present. */
export function KeyedIndex<T>(props: {
  each: readonly T[] | undefined | null;
  keyOf: (item: T) => string;
  fallback?: JSX.Element;
  children: (item: () => T, index: () => number) => JSX.Element;
}): JSX.Element {
  const entries = createMemo(() => {
    const used = new Set<string>();
    return (props.each ?? []).map((item) => {
      // Duplicate keys are distinguished by occurrence.
      const key = props.keyOf(item);
      let slot = key;
      for (let occurrence = 1; used.has(slot); occurrence++) slot = `${key}\u0000${occurrence}`;
      used.add(slot);
      return { slot, item };
    });
  });
  return (
    <For each={entries()} keyed={(entry) => entry.slot} fallback={props.fallback}>
      {(entry, index) => {
        const item = createMemo(() => entry().item);
        return <>{props.children(item, index)}</>;
      }}
    </For>
  );
}
