import { For, Show, createEffect, createMemo, createSignal, untrack } from "solid-js";
import type { EditorWindow } from "../../platform/windows/editor-windows.ts";
import {
  createOverlayScopeFocusTrap,
  shellChromeInertTargets,
} from "../../platform/interaction/modal-focus-trap.ts";

export type PeerViewSwitcherProps = {
  views: readonly EditorWindow[];
  onFocus: (view: EditorWindow) => void;
  onClose: (view: EditorWindow) => void | boolean | Promise<void | boolean>;
  onOpenChange?: (open: boolean) => void;
};

export type PeerViewSwitcherHandle = {
  open: () => void;
  isOpen: () => boolean;
  cancel: () => void;
};

/** Closing the main window only hides the workspace, so it is focus-only. */
const closable = (view: EditorWindow) =>
  view.nativeLabel !== null && view.nativeLabel !== "main";

/** Switches among peer views for the focused subject. */
export function PeerViewSwitcher(
  props: PeerViewSwitcherProps & {
    ref?: (handle: PeerViewSwitcherHandle) => void;
  },
) {
  const [open, setOpen] = createSignal(false);
  const [selectedId, setSelectedId] = createSignal<string | null>(null);
  const [closingIds, setClosingIds] = createSignal<ReadonlySet<string>>(new Set());
  let lastKnownIndex = 0;
  let dialogEl: HTMLDivElement | undefined;

  const rows = () => props.views;

  const close = () => {
    if (!untrack(open)) return;
    setOpen(false);
    setSelectedId(null);
    setClosingIds(new Set<string>());
    lastKnownIndex = 0;
    props.onOpenChange?.(false);
  };

  const activeIndex = createMemo(() => {
    const list = rows();
    if (!open() || list.length === 0) return -1;
    const id = selectedId();
    if (id !== null) {
      const found = list.findIndex((view) => view.clientId === id);
      if (found >= 0) return found;
    }
    return Math.min(Math.max(0, lastKnownIndex), list.length - 1);
  });

  const selectByIndex = (nextIndex: number) => {
    const view = rows()[nextIndex];
    if (!view) return;
    lastKnownIndex = nextIndex;
    setSelectedId(view.clientId);
  };

  const requestClose = (view: EditorWindow) => {
    if (!closable(view)) return;
    if (closingIds().has(view.clientId)) return;
    setClosingIds((prev) => {
      const next = new Set(prev);
      next.add(view.clientId);
      return next;
    });
    void Promise.resolve(props.onClose(view))
      .catch(() => false)
      .finally(() => {
        setClosingIds((prev) => {
          if (!prev.has(view.clientId)) return prev;
          const next = new Set(prev);
          next.delete(view.clientId);
          return next;
        });
      });
  };

  props.ref?.({
    open: () => {
      const first = rows()[0];
      if (!first) return;
      lastKnownIndex = 0;
      setSelectedId(first.clientId);
      setClosingIds(new Set<string>());
      setOpen(true);
      props.onOpenChange?.(true);
    },
    isOpen: open,
    cancel: close,
  });

  createOverlayScopeFocusTrap(open, () => dialogEl, {
    autoFocus: false,
    inertTarget: () => shellChromeInertTargets(),
  });

  createEffect(
    () => [open(), rows(), activeIndex(), selectedId()] as const,
    ([visible, list, idx, currentId]) => {
      if (!visible) return;
      if (list.length === 0) {
        close();
        return;
      }
      const resolved = idx >= 0 ? list[idx] : undefined;
      if (resolved) {
        lastKnownIndex = idx;
        if (currentId !== resolved.clientId) setSelectedId(resolved.clientId);
      }
    },
  );

  createEffect(open, (visible) => {
    if (!visible) return;
    // Blur cancels the open switcher.
    window.addEventListener("blur", close);
    const dialog = dialogEl;
    queueMicrotask(() => {
      if (open() && dialog?.isConnected) dialog.focus();
    });
    return () => window.removeEventListener("blur", close);
  }, { schedule: true });

  const onDialogKeyDown = (e: KeyboardEvent) => {
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      const count = rows().length;
      if (count === 0) return;
      const cur = activeIndex();
      const base = cur >= 0 ? cur : 0;
      const next =
        e.key === "ArrowDown" ? (base + 1) % count : (base - 1 + count) % count;
      selectByIndex(next);
      return;
    }
    if (e.key === "Enter") {
      e.preventDefault();
      const view = rows()[activeIndex()];
      if (!view) return;
      close();
      props.onFocus(view);
      return;
    }
    if (e.key === "Backspace" || (e.key === "Delete" && !e.metaKey)) {
      e.preventDefault();
      const view = rows()[activeIndex()];
      if (!view || !closable(view)) return;
      requestClose(view);
    }
  };

  return (
    <Show when={open() && rows().length > 0}>
      <div
        class="recent-switcher-backdrop"
        data-testid="peer-view-switcher-backdrop"
      >
        <div
          ref={(el) => {
            dialogEl = el;
          }}
          class="recent-switcher"
          role="dialog"
          aria-modal="true"
          aria-label="Switch view"
          data-testid="peer-view-switcher"
          tabindex="-1"
          onKeyDown={onDialogKeyDown}
        >
          <ul class="recent-switcher__list">
            <For each={rows()}>
              {(view, i) => (
                <li class="peer-view-switcher__item">
                  <button
                    type="button"
                    class={["recent-switcher__row", {
                      "recent-switcher__row--active": i() === activeIndex(),
                    }]}
                    data-testid="peer-view-switcher-row"
                    data-active={i() === activeIndex() ? "true" : undefined}
                    data-view-label={view.nativeLabel ?? undefined}
                    aria-current={i() === activeIndex() ? "true" : undefined}
                    onMouseEnter={() => selectByIndex(i())}
                    onClick={() => {
                      selectByIndex(i());
                      close();
                      props.onFocus(view);
                    }}
                  >
                    <span class="recent-switcher__primary">
                      {view.label}
                    </span>
                    <span class="recent-switcher__project">{view.title}</span>
                  </button>
                  <Show when={closable(view)}>
                    <button
                      type="button"
                      class="peer-view-switcher__close"
                      data-testid="peer-view-switcher-close"
                      aria-label={`Close ${view.label.toLowerCase()}`}
                      onClick={(e) => {
                        e.stopPropagation();
                        requestClose(view);
                      }}
                    >
                      Close
                    </button>
                  </Show>
                </li>
              )}
            </For>
          </ul>
          <p class="recent-switcher__hint">Enter to focus · Delete to close</p>
        </div>
      </div>
    </Show>
  );
}
