import { createSignal } from "solid-js";

/**
 * Editor commands read the selected preference before Solid commits a paint.
 * Publish each choice through a signal for reactive consumers.
 */
export function createEditorPreference<T>(initial: T): [() => T, (value: T) => void] {
  let current = initial;
  const [revision, setRevision] = createSignal(0);
  return [
    () => {
      revision();
      return current;
    },
    (value) => {
      if (Object.is(current, value)) return;
      current = value;
      setRevision((previous) => previous + 1);
    },
  ];
}
