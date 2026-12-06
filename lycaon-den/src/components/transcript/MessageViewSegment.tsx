import { Show, createEffect, createMemo, createSignal, onCleanup } from "solid-js";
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
        // Keep exact-fit names whole; fit truncated names inside floor(width).
        if (measure) {
          const fitted = measure(name) <= Math.ceil(width) ? name : fitName(name, Math.floor(width), measure);
          setShown(fitted);
          if (fitted !== name) {
            requestAnimationFrame(() => {
              const inner = element.firstElementChild as HTMLElement | null;
              if (!inner || inner.scrollWidth <= inner.clientWidth) return;
              const slack = inner.scrollWidth - inner.clientWidth;
              setShown(fitName(name, Math.max(0, Math.floor(width) - slack - 1), measure));
            });
          }
        }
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
  first: ViewPlace;
  others: readonly ViewPlace[];
  selected: boolean;
  onOpen: (target: ViewPlaceTarget) => void;
  /** The bar stays visible while its list is open. */
  onListChange: (open: boolean) => void;
}) {
  const [anchor, setAnchor] = createSignal<HTMLElement | null>(null);
  const listed = () => props.others.length > 0;
  const inert = () => !listed() && !props.first.target;
  const list = (next: HTMLElement | null) => {
    setAnchor(next);
    props.onListChange(next !== null);
  };
  onCleanup(() => props.onListChange(false));
  const items = createMemo((): ContextMenuItem[] => [
    { header: true, label: LIST_HEADING },
    ...[props.first, ...props.others].map((place): ContextMenuItem => {
      const target = place.target;
      const row = { label: place.name, description: place.detail || undefined };
      return target ? { ...row, onSelect: () => props.onOpen(target) } : { ...row, disabled: true };
    }),
  ]);
  const label = () => {
    if (listed()) return `${LIST_HEADING}: ${props.first.name} and ${props.others.length} more`;
    return inert() ? `In view: ${props.first.tip}` : `Open ${props.first.name}, in view when you sent this`;
  };
  const tip = () => (listed() ? LIST_HEADING : `In view: ${props.first.tip}`);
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
        aria-haspopup={listed() ? "menu" : undefined}
        aria-expanded={listed() ? (anchor() ? "true" : "false") : undefined}
        data-tip={tip()}
        data-tip-pos="below"
        onClick={(event) => {
          const target = props.first.target;
          if (listed()) list(anchor() ? null : event.currentTarget);
          else if (target) props.onOpen(target);
        }}
      >
        <ThemeIcon slot={props.first.icon} size={14} />
        <FittedName name={props.first.name} />
        <Show when={props.first.lines}><span class="den-msg-actions__view-lines">{props.first.lines}</span></Show>
        <Show when={listed()}><span class="den-msg-actions__view-more">+{props.others.length}</span></Show>
      </button>
      <Show when={anchor()} keyed>
        {(element) => (
          <ContextMenu anchor={element} items={items()} label={LIST_HEADING} gap={4} wrapLabels onDismiss={() => list(null)} />
        )}
      </Show>
    </>
  );
}
