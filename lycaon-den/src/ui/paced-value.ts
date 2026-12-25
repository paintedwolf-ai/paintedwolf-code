import { createEffect, createMemo, createSignal, untrack, type Accessor } from "solid-js";
import { prefersReducedMotion } from "../platform/interaction/reduced-motion.ts";

type Pace<T> = {
  visible?: Accessor<boolean>;
  immediate?: Accessor<boolean>;
} & (
  | { sampleMs: number }
  | { identity?: Accessor<unknown>; minIntervalMs?: number; fadeOutMs: number; fadeFrom: (value: T) => boolean }
);

/** Sample expensive sources on a fixed clock, or coalesce changes until a visual swap. */
export function createPacedValue<T>(source: Accessor<T>, options: Pace<T>) {
  const initial = untrack(source);
  const [value, setValue] = createSignal<T>(() => initial);
  const [out, setOut] = createSignal(false);
  const visible = createMemo(() => options.visible?.() ?? true);
  const immediate = createMemo(() => options.immediate?.() ?? false);
  const publish = (next: T) => {
    setValue(() => next);
    setOut(false);
  };

  if ("sampleMs" in options) {
    createEffect(visible, (showing) => {
      if (!showing) return;
      const timer = globalThis.setInterval(() => publish(source()), options.sampleMs);
      return () => globalThis.clearInterval(timer);
    });
    // Subscribe to the source only during live progress. Resample on exit.
    createEffect(
      () => visible() ? { next: immediate() ? source() : untrack(source) } : undefined,
      (sample) => { if (sample) publish(sample.next); },
    );
    return { value, out };
  }

  const current = createMemo(source);
  let started = performance.now();
  createEffect(
    () => ({ next: current(), showing: visible(), key: options.identity?.(), live: immediate() }),
    ({ next, showing, key, live }, previous) => {
      if (!showing || !previous?.showing || key !== previous.key || live || previous.live) {
        started = performance.now();
        publish(next);
        return;
      }
      const displayed = untrack(value);
      if (Object.is(next, displayed)) {
        setOut(false);
        return;
      }

      let timer: ReturnType<typeof globalThis.setTimeout> | undefined;
      const swap = () => {
        started = performance.now();
        if (options.fadeFrom(displayed) && !prefersReducedMotion()) {
          setOut(true);
          timer = globalThis.setTimeout(() => publish(next), options.fadeOutMs);
        } else {
          publish(next);
        }
      };
      // Replacements share the original deadline, even during continuous input.
      const remaining = started + (options.minIntervalMs ?? 0) - performance.now();
      if (remaining > 0) timer = globalThis.setTimeout(swap, remaining);
      else swap();
      return () => globalThis.clearTimeout(timer);
    },
  );
  return { value, out };
}
