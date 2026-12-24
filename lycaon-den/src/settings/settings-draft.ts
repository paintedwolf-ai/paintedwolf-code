import { createSignal } from "solid-js";

/**
 * A JSON settings draft advances its baseline without replacing unacknowledged edits.
 * Its version names the stored settings those edits were made on.
 */
export function createSettingsDraft<T>(initial: T) {
  let current = { value: initial, baseline: JSON.stringify(initial), version: "" };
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
    version: () => current.version,
    /** A save of this draft was stored as this version. */
    stored(version: string) {
      current = { ...current, version };
    },
    /** Discards the edits for the settings as they are stored now. */
    replace(next: T, version: string) {
      const baseline = JSON.stringify(next);
      publish({ value: JSON.parse(baseline) as T, baseline, version });
    },
    receive(next: T, synchronize: (apply: () => void) => void, version = "") {
      const baseline = JSON.stringify(next);
      if (JSON.stringify(current.value) !== current.baseline) {
        publish({ ...current, baseline });
      } else {
        synchronize(() => publish({ value: JSON.parse(baseline) as T, baseline, version }));
      }
    },
  };
}
