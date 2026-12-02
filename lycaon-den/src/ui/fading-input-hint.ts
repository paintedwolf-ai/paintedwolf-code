import { createEffect, createSignal, untrack, type Accessor } from "solid-js";
import { prefersReducedMotion } from "../platform/interaction/reduced-motion.ts";

const HINT_FADE_MS = 120;

export function createFadingInputHint(
  source: Accessor<string | undefined>,
  visible: Accessor<boolean>,
) {
  const [text, setText] = createSignal(untrack(source));
  const [out, setOut] = createSignal(false);

  createEffect(() => [source(), visible()] as const, ([next, showing]) => {
    const previous = untrack(text);
    if (!showing || prefersReducedMotion() || !previous || next === previous) {
      setText(() => next);
      setOut(false);
      return;
    }

    setOut(true);
    const timer = globalThis.setTimeout(() => {
      setText(() => next);
      setOut(false);
    }, HINT_FADE_MS);
    return () => globalThis.clearTimeout(timer);
  });

  return { text, out };
}
