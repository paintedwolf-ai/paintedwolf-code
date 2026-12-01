import { Show, createEffect, createMemo, createSignal } from "solid-js";
import type { JSX } from "@solidjs/web";
import { ResidentPortal } from "../../components/primitives/ResidentPortal.tsx";

/** Hosts pinned rows; each slot positions itself within the band. */
export function FilesTreeStickyOverlay(props: {
  host: HTMLElement | undefined;
  /** Covered height above tree content. */
  height: number;
  onKeyDown?: (event: KeyboardEvent) => void;
  /** Passively forwards wheel input to the sibling scroller. */
  onWheel?: (event: WheelEvent) => void;
  children: JSX.Element;
}) {
  const [overlay, setOverlay] = createSignal<HTMLDivElement>();
  const shown = createMemo(() => Boolean(props.host) && props.height > 0);
  createEffect(() => ({
    element: shown() ? overlay() : undefined,
    onWheel: props.onWheel,
  }), ({ element, onWheel }) => {
    if (!element || !onWheel) return;
    element.addEventListener("wheel", onWheel, { passive: true });
    return () => element.removeEventListener("wheel", onWheel);
  });
  return (
    <Show when={props.host} keyed>
      {(host) => (
        <Show when={props.height > 0}>
          <ResidentPortal mount={host}>
            <div
              class="den-files-tree-sticky"
              role="region"
              aria-label="Sticky folders"
              data-testid="files-tree-sticky"
              onKeyDown={props.onKeyDown}
              ref={setOverlay}
              style={{ height: `${Math.ceil(props.height)}px` }}
            >
              {props.children}
            </div>
          </ResidentPortal>
        </Show>
      )}
    </Show>
  );
}
