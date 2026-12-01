import { createEffect, createSignal } from "solid-js";
import type { JSX } from "@solidjs/web";
import { prefersReducedMotion } from "../../platform/interaction/reduced-motion.ts";
import { afterPaint } from "../../ui/surface-reveal.ts";

type Props = {
  "data-testid": string;
  "aria-labelledby": string;
  children: JSX.Element;
};

/** Fades the page in after its first paint. */
export function OnboardingStepPage(props: Props) {
  const [open, setOpen] = createSignal(false);

  createEffect(() => undefined, () => {
    if (prefersReducedMotion()) {
      setOpen(true);
      return;
    }
    return afterPaint(() => setOpen(true));
  });

  return (
    <section
      class={["onboarding-gate__page", { "onboarding-gate__page--open": open() }]}
      data-testid={props["data-testid"]}
      aria-labelledby={props["aria-labelledby"]}
    >
      <div class="onboarding-gate__page-body">{props.children}</div>
    </section>
  );
}
