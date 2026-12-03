import {
  For,
  Show,
  createEffect,
  createMemo,
  createSignal,
  onCleanup,
  type Accessor,
} from "solid-js";
import type { IconSlot } from "../../contributions/theme-vocabulary.generated.ts";
import { focusWithoutScroll } from "../../platform/interaction/focus.ts";
import { ThemeIcon } from "../primitives/ThemeIcon.tsx";
import { MessageTime } from "./TranscriptTimeRows.tsx";
import { MessageViewSegment, VIEW_SEGMENT_ID } from "./MessageViewSegment.tsx";
import type { ViewPlace, ViewPlaceTarget } from "./view-places.ts";

export type MessageActionAlignment = "start" | "end";

export type MessageActionFeedback = {
  label: string;
  icon: IconSlot;
};

export type MessageActionItem = {
  /** Stable key within the toolbar for roving focus. */
  id: string;
  /** Accessible name read by assistive tech. */
  label: string;
  /** Themeable icon slot rendered inside the button. */
  icon: IconSlot;
  /** Brief confirmation state shown after activation (such as Copy → Copied). */
  feedback?: MessageActionFeedback;
  /** Optional hover tooltip text, positioned below the toolbar. */
  tip?: string;
  /** Keeps the button mounted in place with `aria-disabled="true"` while unavailable. */
  disabled?: boolean;
  /** Danger hover emphasis for truncating or destructive actions. */
  danger?: boolean;
  /** Optional `data-testid` for queries and harness helpers. */
  testId?: string;
  onSelect: () => void;
};

export type MessageActionsProps = {
  /** Message timestamp rendered as relative "time ago" ahead of the buttons. */
  ts?: string;
  /** What the sender had in view, ahead of the time. */
  view?: { places: readonly ViewPlace[]; onOpen: (target: ViewPlaceTarget) => void };
  /** Horizontal anchor under the message: `"end"` (bottom-right) or `"start"` (bottom-left). */
  align?: MessageActionAlignment;
  /** Relevant action buttons for this message, rendered in order. */
  actions: readonly MessageActionItem[];
};

export function copyMessageAction(onCopy: () => void): MessageActionItem {
  return {
    id: "copy",
    label: "Copy",
    icon: "copy",
    feedback: { label: "Copied", icon: "check" },
    testId: "bubble-copy",
    onSelect: onCopy,
  };
}

type UserMessageActionOptions = {
  onCopy?: () => void;
  onEdit?: () => void;
  onRewind?: () => void;
  /** Edit and rewind wait for the session to go idle. */
  recoveryHeld?: boolean;
};

export function buildUserMessageActions(
  options: UserMessageActionOptions,
): MessageActionItem[] {
  const items: MessageActionItem[] = [];
  if (options.onCopy) {
    items.push(copyMessageAction(options.onCopy));
  }
  if (options.onEdit) {
    const held = options.recoveryHeld === true;
    items.push({
      id: "edit",
      label: "Edit from here",
      icon: "edit",
      tip: held ? "Edit after this turn finishes" : undefined,
      disabled: held,
      testId: "user-bubble-edit",
      onSelect: options.onEdit,
    });
  }
  if (options.onRewind) {
    const held = options.recoveryHeld === true;
    items.push({
      id: "rewind",
      label: "Rewind to here",
      icon: "rewind",
      tip: held ? "Rewind after this turn finishes" : undefined,
      disabled: held,
      danger: true,
      testId: "user-bubble-rewind",
      onSelect: options.onRewind,
    });
  }
  return items;
}

export type AssistantMessageActionOptions = {
  onCopy?: () => void;
};

export function buildAssistantMessageActions(
  options: AssistantMessageActionOptions,
): MessageActionItem[] {
  const items: MessageActionItem[] = [];
  if (options.onCopy) {
    items.push(copyMessageAction(options.onCopy));
  }
  return items;
}

const ACTION_FEEDBACK_MS = 1200;

function moveToolbarFocus(root: HTMLElement, delta: number) {
  const buttons = [...root.querySelectorAll<HTMLButtonElement>("button")];
  const current = buttons.indexOf(document.activeElement as HTMLButtonElement);
  if (current < 0) return;
  const next = buttons[(current + delta + buttons.length) % buttons.length];
  focusWithoutScroll(next);
}

function MessageActionButton(props: {
  item: Accessor<MessageActionItem>;
  selected: boolean;
}) {
  const [flashing, setFlashing] = createSignal(false);
  let flashTimer: ReturnType<typeof setTimeout> | undefined;

  const clearFlash = () => {
    if (flashTimer) {
      clearTimeout(flashTimer);
      flashTimer = undefined;
    }
    setFlashing(false);
  };

  createEffect(
    () => props.item().id,
    (_, previous) => { if (previous !== undefined) clearFlash(); },
  );

  onCleanup(() => {
    if (flashTimer) clearTimeout(flashTimer);
  });

  const activeFeedback = () => (flashing() ? props.item().feedback : undefined);
  const label = () => activeFeedback()?.label ?? props.item().label;
  const icon = () => activeFeedback()?.icon ?? props.item().icon;
  const tip = () => props.item().tip;

  const handleClick = () => {
    const current = props.item();
    if (current.disabled) return;
    current.onSelect();
    if (!current.feedback) return;
    setFlashing(true);
    if (flashTimer) clearTimeout(flashTimer);
    flashTimer = setTimeout(() => {
      flashTimer = undefined;
      setFlashing(false);
    }, ACTION_FEEDBACK_MS);
  };

  return (
    <button
      type="button"
      class={["den-msg-actions__btn den-inset-icon-btn", { "den-msg-actions__btn--danger": props.item().danger === true }]}
      data-testid={props.item().testId}
      data-message-action={props.item().id}
      tabindex={props.selected ? 0 : -1}
      aria-label={label()}
      aria-disabled={props.item().disabled ? "true" : undefined}
      data-tip={tip()}
      data-tip-pos={tip() ? "below" : undefined}
      onClick={handleClick}
    >
      <ThemeIcon slot={icon()} size={14} />
    </button>
  );
}

export function MessageActions(props: MessageActionsProps) {
  const [activeAction, setActiveAction] = createSignal<string | undefined>(undefined);
  const [listOpen, setListOpen] = createSignal(false);
  const view = createMemo(() => {
    const [first, ...others] = props.view?.places ?? [];
    return first && { first, others };
  });
  const selectedActionId = () => {
    const ids = [...(view() ? [VIEW_SEGMENT_ID] : []), ...props.actions.map((item) => item.id)];
    const current = activeAction();
    return current && ids.includes(current) ? current : ids[0];
  };

  const validTimestamp = createMemo(() => {
    const ts = props.ts;
    return ts && Number.isFinite(Date.parse(ts)) ? ts : undefined;
  });
  const align = () => props.align ?? "end";

  return (
    <Show when={props.actions.length > 0 || validTimestamp() !== undefined || view()}>
      <div
        class={["den-msg-actions", { "den-msg-actions--start": align() === "start" }]}
        data-align={align()}
        data-list-open={listOpen() ? "" : undefined}
        role="toolbar"
        aria-label="Message actions"
        data-testid="message-actions"
        onFocusIn={(e) => {
          const action = (e.target as HTMLElement).closest<HTMLElement>(
            "[data-message-action]",
          )?.dataset.messageAction;
          if (action) setActiveAction(action);
        }}
        onKeyDown={(e) => {
          if (e.key === "ArrowRight") {
            e.preventDefault();
            moveToolbarFocus(e.currentTarget, 1);
          } else if (e.key === "ArrowLeft") {
            e.preventDefault();
            moveToolbarFocus(e.currentTarget, -1);
          }
        }}
      >
        <Show when={view()} keyed>
          {(current) => (
            <MessageViewSegment
              first={current.first}
              others={current.others}
              selected={selectedActionId() === VIEW_SEGMENT_ID}
              onOpen={(target) => props.view?.onOpen(target)}
              onListChange={setListOpen}
            />
          )}
        </Show>
        <Show when={view() && (validTimestamp() !== undefined || props.actions.length > 0)}>
          <span class="den-msg-actions__sep" aria-hidden="true" />
        </Show>
        <Show when={validTimestamp()} keyed>
          {(ts) => <MessageTime ts={ts} placement="toolbar" />}
        </Show>
        <Show when={validTimestamp() !== undefined && props.actions.length > 0}>
          <span class="den-msg-actions__sep" aria-hidden="true" />
        </Show>
        <For each={props.actions} keyed={false}>
          {(item) => (
            <MessageActionButton
              item={item}
              selected={selectedActionId() === item().id}
            />
          )}
        </For>
      </div>
    </Show>
  );
}
