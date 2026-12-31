import { createSignal } from "solid-js";

export type SettingsDraftSaveToken = {
  readonly version: number;
  readonly generation: number;
};

/** A JSON settings draft advances its baseline without replacing unacknowledged edits. */
export function createSettingsDraft<T>(initial: T) {
  let current = { value: initial, baseline: JSON.stringify(initial) };
  let version = 0;
  let generation = 0;
  let activeSaves = 0;
  const [state, setState] = createSignal(current);
  const publish = (next: typeof current) => {
    current = next;
    setState(next);
  };
  return {
    value: () => state().value,
    version: () => version,
    set(next: T | ((previous: T) => T)) {
      version += 1;
      const value = typeof next === "function"
        ? (next as (previous: T) => T)(current.value)
        : next;
      publish({ ...current, value });
    },
    dirty: () => {
      const snapshot = state();
      return JSON.stringify(snapshot.value) !== snapshot.baseline;
    },
    beginSave(): SettingsDraftSaveToken {
      activeSaves += 1;
      return { version, generation };
    },
    endSave(token: SettingsDraftSaveToken) {
      if (token.generation !== generation) return;
      if (activeSaves > 0) activeSaves -= 1;
    },
    acknowledgeSave(
      next: T,
      token: SettingsDraftSaveToken,
      synchronize: (apply: () => void) => void,
    ): boolean {
      if (token.generation !== generation) return false;
      const baseline = JSON.stringify(next);
      if (version !== token.version) {
        publish({ ...current, baseline });
        return false;
      }
      synchronize(() => publish({ value: JSON.parse(baseline) as T, baseline }));
      return true;
    },
    reset(next: T, synchronize: (apply: () => void) => void) {
      generation += 1;
      activeSaves = 0;
      const baseline = JSON.stringify(next);
      synchronize(() => publish({ value: JSON.parse(baseline) as T, baseline }));
    },
    receive(next: T, synchronize: (apply: () => void) => void): boolean {
      const baseline = JSON.stringify(next);
      if (activeSaves > 0 || JSON.stringify(current.value) !== current.baseline) {
        publish({ ...current, baseline });
        return false;
      }
      synchronize(() => publish({ value: JSON.parse(baseline) as T, baseline }));
      return true;
    },
  };
}
