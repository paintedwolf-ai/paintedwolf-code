import { createEffect } from "solid-js";
import type { JSX } from "@solidjs/web";
import { attachThemedViewportScrollbar } from "../../platform/scrolling/themed-scrollbars.ts";

/** The project rail. Its scrollbar sits in the frame, outside the scroll extent it measures. */
export function ShellNavRail(props: { children: JSX.Element }) {
  let frame!: HTMLDivElement;
  let nav!: HTMLElement;
  let content!: HTMLDivElement;
  createEffect(() => undefined, () =>
    attachThemedViewportScrollbar(frame, nav, { axis: "y", extent: content }),
    { schedule: true },
  );
  return (
    <div ref={frame} class="den-shell-nav-frame">
      <nav ref={nav} class="den-shell-nav" aria-label="Main" data-testid="shell-nav-rail">
        <div ref={content} class="den-shell-nav-content">
          {props.children}
        </div>
      </nav>
    </div>
  );
}
