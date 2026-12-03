import { Show, createEffect, createMemo, createSignal } from "solid-js";
import { observeSharedContentBox } from "../../layout/shared-resize-observer.ts";
import { ContextMenu, type ContextMenuItem } from "../ContextMenu.tsx";
import { ThemeIcon } from "../primitives/ThemeIcon.tsx";
import { fitName, type ViewPlace, type ViewPlaceTarget } from "./view-places.ts";

export const VIEW_SEGMENT_ID = "view";
const LIST_HEADING = "In view when you sent this";

let measuring: CanvasRenderingContext2D | null | undefined;

function textMeasure(element: HTMLElement): ((text: string) => number) | undefined {
  measuring ??= document.createElement("canvas").getContext("2d");
  const context = measuring;
  if (!context) return undefined;
  const { fontStyle, fontWeight, fontSize, fontFamily } = getComputedStyle(element);
  context.font = `${fontStyle} ${fontWeight} ${fontSize} ${fontFamily}`;
  return (text) => context.measureText(text).width;
}

/** The full name sizes the box, so cutting the visible text never resizes it. */
function FittedName(props: { name: string }) {
  const [box, setBox] = createSignal<HTMLElement>();
  const [shown, setShown] = createSignal<string>();
  createEffect(
    () => [box(), props.name] as const,
    ([element, name]) => {
      setShown(undefined);
      if (!element) return;
      return observeSharedContentBox(element, ({ width }) => {
        const measure = textMeasure(element);
        // Rounding up keeps a name that fits exactly whole.
        if (measure) setShown(fitName(name, Math.ceil(width), measure));
      });
    },
  );
  return (
    <span ref={setBox} class="den-msg-actions__view-name" data-name={props.name}>
      <span>{shown() ?? props.name}</span>
    </span>
  );
}

/** What the sender had in view: one place opens, several list themselves. */
export function MessageViewSegment(props: {
  places: readonly ViewPlace[];
  selected: boolean;
  onOpen: (target: ViewPlaceTarget) => void;
  /** The bar stays visible while its list is open. */
  onListChange: (open: boolean) => void;
}) {
  const [anchor, setAnchor] = createSignal<HTMLElement | null>(null);
  const first = () => props.places[0]!;
  const others = () => props.places.length - 1;
  const inert = () => others() === 0 && !first().target;
  const list = (next: HTMLElement | null) => {
    setAnchor(next);
    props.onListChange(next !== null);
  };
  const items = createMemo((): ContextMenuItem[] => [
    { header: true, label: LIST_HEADING },
    ...props.places.map((place): ContextMenuItem => {
      const target = place.target;
      const row = { label: place.name, description: place.detail || undefined };
      return target ? { ...row, onSelect: () => props.onOpen(target) } : { ...row, disabled: true };
    }),
  ]);
  const label = () => {
    if (others() > 0) return `${LIST_HEADING}: ${first().name} and ${others()} more`;
    return inert() ? `In view: ${first().tip}` : `Open ${first().name}, in view when you sent this`;
  };
  const tip = () => (others() > 0 ? LIST_HEADING : `In view: ${first().tip}`);
  return (
    <>
      <button
        type="button"
        class="den-msg-actions__view"
        data-testid="message-view"
        data-message-action={VIEW_SEGMENT_ID}
        tabindex={props.selected ? 0 : -1}
        aria-label={label()}
        aria-disabled={inert() ? "true" : undefined}
        aria-haspopup={others() > 0 ? "menu" : undefined}
        aria-expanded={others() > 0 ? (anchor() ? "true" : "false") : undefined}
        data-tip={tip()}
        data-tip-pos="below"
        onClick={(event) => {
          const target = first().target;
          if (others() > 0) list(anchor() ? null : event.currentTarget);
          else if (target) props.onOpen(target);
        }}
      >
        <ThemeIcon slot={first().icon} size={14} />
        <FittedName name={first().name} />
        <Show when={first().lines}>{(lines) => <span class="den-msg-actions__view-lines">{lines()}</span>}</Show>
        <Show when={others() > 0}><span class="den-msg-actions__view-more">+{others()}</span></Show>
      </button>
      <Show when={anchor()} keyed>
        {(element) => (
          <ContextMenu anchor={element} items={items()} label={LIST_HEADING} gap={4} wrapLabels onDismiss={() => list(null)} />
        )}
      </Show>
    </>
  );
}
