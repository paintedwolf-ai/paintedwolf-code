import type { Accessor } from "solid-js";
import { createPacedValue } from "./paced-value.ts";

export function createFadingInputHint(
  source: Accessor<string | undefined>,
  visible: Accessor<boolean>,
) {
  const { value, out } = createPacedValue(source, {
    visible,
    fadeOutMs: 120,
    fadeFrom: Boolean,
  });
  return { text: value, out };
}
