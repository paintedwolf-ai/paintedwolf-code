import { createSignal } from "solid-js";

/** A JSON settings draft advances its baseline without replacing unacknowledged edits. */
export function createSettingsDraft<T>(initial: T) {
  let current = { value: initial, baseline: JSON.stringify(initial) };
  const [state, setState] = createSignal(current);
  const publish = (next: typeof current) => {
    current = next;
    setState(next);
  };
  return {
    value: () => state().value,
    set(next: T | ((previous: T) => T)) {
      const value = typeof next === "function"
        ? (next as (previous: T) => T)(current.value)
        : next;
      publish({ ...current, value });
    },
    dirty: () => {
      const snapshot = state();
      return JSON.stringify(snapshot.value) !== snapshot.baseline;
    },
    receive(next: T, synchronize: (apply: () => void) => void) {
      const baseline = JSON.stringify(next);
      if (JSON.stringify(current.value) !== current.baseline) {
        publish({ ...current, baseline });
      } else {
        synchronize(() => publish({ value: JSON.parse(baseline) as T, baseline }));
      }
    },
  };
}
