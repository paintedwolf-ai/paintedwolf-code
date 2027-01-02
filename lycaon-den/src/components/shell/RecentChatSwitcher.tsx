import { For, Show, createEffect, createSignal, onCleanup, untrack } from "solid-js";
import { ATTENTION_CLASS_LABEL } from "../../attention/attention-model.ts";
import {
  initialMruIndex,
  nextMruIndex,
  type MruEntry,
} from "../../chat/session/mru-switcher-model.ts";
import {
  createOverlayScopeFocusTrap,
  shellChromeInertTargets,
} from "../../platform/interaction/modal-focus-trap.ts";

export type RecentChatSwitcherProps = {
  /** Most-recently-visited first; index 0 is the chat currently in front. */
  entries: readonly MruEntry[];
  onCommit: (entry: MruEntry) => void;
};

export type RecentChatSwitcherHandle = {
  /** Open on the neighbouring entry, or step if already open. */
  step: (direction: 1 | -1) => void;
  /** True while the gesture is on screen. */
  isOpen: () => boolean;
  /** Dismiss without navigating. */
  cancel: () => void;
};

/** Hold-to-cycle switcher for recent chats, falling back to clear-choice mode when no modifier is held. */
export function RecentChatSwitcher(
  props: RecentChatSwitcherProps & { ref?: (handle: RecentChatSwitcherHandle) => void },
) {
  const [open, setOpen] = createSignal(false);
  const [index, setIndex] = createSignal(0);
  const [holdToCommit, setHoldToCommit] = createSignal(false);
  const openingModifiers = new Set<string>();
  let dialogEl: HTMLDivElement | undefined;

  // Track real Control/Meta key-down state regardless of whether opening came
  // from keyboard dispatch, a native menu accelerator, or a click.
  const heldModifiers = new Set<string>();
  const onGlobalKeyDown = (e: KeyboardEvent) => {
    if (e.key === "Control" || e.key === "Meta") {
      heldModifiers.add(e.key);
      return;
    }
    if (e.ctrlKey) heldModifiers.add("Control");
    if (e.metaKey) heldModifiers.add("Meta");
  };
  const onGlobalKeyUp = (e: KeyboardEvent) => {
    if (e.key === "Control" || e.key === "Meta") {
      heldModifiers.delete(e.key);
    }
  };
  const onGlobalBlur = () => {
    heldModifiers.clear();
  };
  window.addEventListener("keydown", onGlobalKeyDown, true);
  window.addEventListener("keyup", onGlobalKeyUp, true);
  window.addEventListener("blur", onGlobalBlur);
  onCleanup(() => {
    window.removeEventListener("keydown", onGlobalKeyDown, true);
    window.removeEventListener("keyup", onGlobalKeyUp, true);
    window.removeEventListener("blur", onGlobalBlur);
  });

  const clearChoiceMode = () => open() && !holdToCommit();

  const close = () => {
    setOpen(false);
    setIndex(0);
    setHoldToCommit(false);
    openingModifiers.clear();
  };

  createEffect(() => props.entries.length, (count) => {
    if (count === 0 && untrack(open)) close();
  });

  const commit = (at: number) => {
    if (!open()) return;
    const entry = props.entries[at];
    close();
    // The current chat is a no-op.
    if (entry && at !== 0) props.onCommit(entry);
  };

  props.ref?.({
    step: (direction) => {
      const count = props.entries.length;
      if (count === 0) return;
      if (!open()) {
        openingModifiers.clear();
        for (const mod of heldModifiers) openingModifiers.add(mod);
        setHoldToCommit(openingModifiers.size > 0);
        setIndex(initialMruIndex(count, direction));
        setOpen(true);
        return;
      }
      setIndex((i) => nextMruIndex(i, count, direction));
    },
    isOpen: open,
    cancel: close,
  });

  createOverlayScopeFocusTrap(clearChoiceMode, () => dialogEl, {
    autoFocus: false,
    inertTarget: () => shellChromeInertTargets(),
  });

  createEffect(clearChoiceMode, (modal) => {
    if (!modal) return;
    const dialog = dialogEl;
    queueMicrotask(() => {
      if (clearChoiceMode() && dialog?.isConnected) dialog.focus();
    });
  }, { schedule: true });

  createEffect(open, (visible) => {
    if (!visible) return;
    const pressedModifiers = new Set<string>();
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.key === "Control" || e.key === "Meta") && !e.repeat) {
        pressedModifiers.add(e.key);
        return;
      }
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        e.stopPropagation();
        const count = props.entries.length;
        if (count === 0) return;
        setIndex((i) => nextMruIndex(i, count, e.key === "ArrowDown" ? 1 : -1));
        return;
      }
      if (e.key === "Enter") {
        e.preventDefault();
        e.stopPropagation();
        commit(index());
        return;
      }
      if (e.key === "Escape") {
        e.preventDefault();
        e.stopPropagation();
        close();
      }
    };
    const onKeyUp = (e: KeyboardEvent) => {
      if (e.key !== "Control" && e.key !== "Meta") return;
      // Ignore modifiers pressed after the switcher opened.
      if (pressedModifiers.delete(e.key)) return;
      // Only releasing a modifier that was held when opening commits the selection.
      if (holdToCommit() && openingModifiers.delete(e.key)) commit(index());
    };
    window.addEventListener("keydown", onKeyDown, true);
    window.addEventListener("keyup", onKeyUp);
    // Blur cancels gestures that cannot receive keyup.
    window.addEventListener("blur", close);
    return () => {
      window.removeEventListener("keydown", onKeyDown, true);
      window.removeEventListener("keyup", onKeyUp);
      window.removeEventListener("blur", close);
    };
  });

  const liveSelection = () => {
    if (!open()) return "";
    const entry = props.entries[index()];
    if (!entry) return "";
    return `Recent chat ${index() + 1} of ${props.entries.length}: ${entry.title}`;
  };

  return (
    <>
      <span
        class="sr-only"
        role="status"
        aria-live="polite"
        aria-atomic="true"
        data-testid="recent-switcher-status"
      >
        {liveSelection()}
      </span>
      <Show when={open() && props.entries.length > 0}>
        <div
          class="recent-switcher-backdrop"
          data-testid="recent-switcher-backdrop"
          onClick={(e) => {
            if (e.target === e.currentTarget) close();
          }}
        >
          <div
            ref={(el) => {
              dialogEl = el;
            }}
            class="recent-switcher"
            role="dialog"
            aria-modal={clearChoiceMode() ? "true" : undefined}
            aria-label="Recent chats"
            data-testid="recent-switcher"
            tabindex="-1"
          >
            <ul class="recent-switcher__list">
              <For each={props.entries}>
                {(entry, i) => (
                  <li>
                    <button
                      type="button"
                      class={["recent-switcher__row", {
                        "recent-switcher__row--active": i() === index(),
                      }]}
                      data-testid="recent-switcher-row"
                      data-active={i() === index() ? "true" : undefined}
                      data-session-id={entry.sessionId}
                      aria-current={i() === index() ? "true" : undefined}
                      onMouseEnter={() => setIndex(i())}
                      onClick={() => commit(i())}
                    >
                      <Show when={entry.attention}>
                        {(att) => (
                          <span
                            class="den-attention-chip__dot recent-switcher__dot"
                            data-attention-class={att().class}
                            aria-label={ATTENTION_CLASS_LABEL[att().class]}
                          />
                        )}
                      </Show>
                      <span class="recent-switcher__primary">{entry.title}</span>
                      <Show when={entry.projectName}>
                        {(name) => (
                          <span class="recent-switcher__project">{name()}</span>
                        )}
                      </Show>
                    </button>
                  </li>
                )}
              </For>
            </ul>
            <p class="recent-switcher__hint">
              {holdToCommit()
                ? "Hold and press again · release to open"
                : "Arrow keys or click · Enter to open · Esc to cancel"}
            </p>
          </div>
        </div>
      </Show>
    </>
  );
}
