import type { JSX } from "@solidjs/web";

/** An optional fixed-position surface with lazily created content. */
export type SlotContent = {
  present: () => boolean;
  children: () => JSX.Element;
};
