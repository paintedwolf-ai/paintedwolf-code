import { For, Show, createEffect, createSignal, onCleanup } from "solid-js";
import { ATTENTION_CLASS_LABEL } from "../../attention/attention-model.ts";
import {
  initialMruIndex,
  nextMruIndex,
  type MruEntry,
} from "../../chat/session/mru-switcher-model.ts";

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

/** Hold-to-cycle switcher for recent chats. */
export function RecentChatSwitcher(
  props: RecentChatSwitcherProps & { ref?: (handle: RecentChatSwitcherHandle) => void },
) {
  const [open, setOpen] = createSignal(false);
  const [index, setIndex] = createSignal(0);
  let openingModifiers: { ctrlKey: boolean; metaKey: boolean } | null = null;
  let commitModifiers = new Set<"Control" | "Meta">();

  if (typeof window !== "undefined") {
    const onCaptureKeyDown = (e: KeyboardEvent) => {
      openingModifiers = { ctrlKey: e.ctrlKey, metaKey: e.metaKey };
      queueMicrotask(() => {
        openingModifiers = null;
      });
    };
    window.addEventListener("keydown", onCaptureKeyDown, true);
    onCleanup(() => window.removeEventListener("keydown", onCaptureKeyDown, true));
  }

  const close = () => {
    setOpen(false);
    setIndex(0);
    commitModifiers.clear();
  };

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
        commitModifiers = new Set<"Control" | "Meta">();
        if (openingModifiers == null) {
          commitModifiers.add("Control");
          commitModifiers.add("Meta");
        } else {
          if (openingModifiers.ctrlKey) commitModifiers.add("Control");
          if (openingModifiers.metaKey) commitModifiers.add("Meta");
        }
        setIndex(initialMruIndex(count, direction));
        setOpen(true);
        return;
      }
      setIndex((i) => nextMruIndex(i, count, direction));
    },
    isOpen: open,
    cancel: close,
  });

  createEffect(open, (visible) => {
    if (!visible) return;
    const onKeyUp = (e: KeyboardEvent) => {
      // Only releasing a modifier that was held when opening commits.
      if (
        (e.key === "Control" || e.key === "Meta") &&
        commitModifiers.has(e.key)
      ) {
        commit(index());
      }
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        e.stopPropagation();
        close();
        return;
      }
      if (
        e.key === "Enter" &&
        !e.ctrlKey &&
        !e.metaKey &&
        !e.altKey &&
        !e.shiftKey
      ) {
        e.preventDefault();
        e.stopPropagation();
        commit(index());
      }
    };
    window.addEventListener("keyup", onKeyUp);
    window.addEventListener("keydown", onKeyDown, true);
    // Blur cancels gestures that cannot receive keyup.
    window.addEventListener("blur", close);
    return () => {
      window.removeEventListener("keyup", onKeyUp);
      window.removeEventListener("keydown", onKeyDown, true);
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
        <div class="recent-switcher-backdrop" data-testid="recent-switcher-backdrop">
          <div
            class="recent-switcher"
            role="dialog"
            aria-label="Recent chats"
            data-testid="recent-switcher"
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
              Hold and press again · release to open
            </p>
          </div>
        </div>
      </Show>
    </>
  );
}
