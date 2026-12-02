import { createEffect, untrack, type Accessor } from "solid-js";
import { useResidentInteractive } from "../../ui/resident-presence-context.tsx";
import {
  activateFocusTrap,
  focusableElements,
  type FocusTrapOptions,
} from "./focus-trap.ts";
import {
  claimOverlayScope,
  claimShortcutBoundary,
} from "../../shortcuts/dispatcher.ts";
import { isImeComposition } from "./ime-composition.ts";

export type SolidTrapOptions = Omit<FocusTrapOptions, "inertTarget"> & {
  inertTarget?: Accessor<HTMLElement | HTMLElement[] | null | undefined>;
  /** Whether deactivation returns focus to the opener. */
  restoreFocus?: Accessor<boolean>;
};

type AnchoredPopoverFocusOptions = {
  trigger: Accessor<HTMLElement | null | undefined>;
  initialFocus?: Accessor<HTMLElement | null | undefined>;
  onEscape: () => void;
};

function createFocusTrap(
  open: Accessor<boolean>,
  container: Accessor<HTMLElement | undefined | null>,
  options: SolidTrapOptions,
): void {
  const interactive = useResidentInteractive();
  createEffect(() => {
    if (!open() || !interactive()) return;
    return { element: container(), inertTarget: options.inertTarget?.() ?? null };
  }, (target) => {
    if (!target) return;
    // A plain JSX ref may be assigned between the compute and the DOM commit.
    const element = target.element ?? untrack(container);
    if (!element) return;
    const handle = activateFocusTrap(element, {
      onEscape: options.onEscape,
      returnFocus: options.returnFocus,
      fallbackFocus: options.fallbackFocus,
      initialFocus: options.initialFocus,
      autoFocus: options.autoFocus,
      inertTarget: target.element ? target.inertTarget : untrack(() => options.inertTarget?.() ?? null),
    });
    return () => handle.deactivate({
      restoreFocus: untrack(() => interactive() && (options.restoreFocus?.() ?? true)),
    });
  }, { schedule: true });
}

/** Publishes overlay shortcut scope while a surface is open. */
export function createOverlayShortcutScope(open: Accessor<boolean>): void {
  const interactive = useResidentInteractive();
  createEffect(
    () => open() && interactive(),
    (isOpen) => isOpen ? claimOverlayScope() : undefined,
    { schedule: true },
  );
}

/** Controls overlay shortcut scope and focus. */
export function createOverlayScopeFocusTrap(
  open: Accessor<boolean>,
  container: Accessor<HTMLElement | undefined | null>,
  options: SolidTrapOptions = {},
): void {
  createOverlayShortcutScope(open);
  createFocusTrap(open, container, options);
}

/** Manages focus for a non-modal anchored popover. */
export function createAnchoredPopoverFocus(
  open: Accessor<boolean>,
  container: Accessor<HTMLElement | null | undefined>,
  options: AnchoredPopoverFocusOptions,
): void {
  const interactive = useResidentInteractive();
  createEffect(() => {
    if (!open() || !interactive()) return;
    return { element: container(), trigger: options.trigger() };
  }, (target) => {
    if (!target) return;
    const element = target.element ?? untrack(container);
    if (!element) return;
    const trigger = target.trigger ?? untrack(options.trigger);
    let active = true;
    const focusInitial = () => {
      if (!active) return;
      const preferred = options.initialFocus?.();
      if (preferred && element.contains(preferred)) {
        preferred.focus({ preventScroll: true });
        return;
      }
      const first = focusableElements(element)[0];
      if (first) {
        first.focus({ preventScroll: true });
        return;
      }
      element.tabIndex = -1;
      element.focus({ preventScroll: true });
    };
    const onKeyDown = (event: KeyboardEvent) => {
      if (isImeComposition(event)) return;
      if (event.key !== "Escape") return;
      event.preventDefault();
      event.stopPropagation();
      options.onEscape();
    };

    queueMicrotask(focusInitial);
    document.addEventListener("keydown", onKeyDown, true);
    return () => {
      active = false;
      document.removeEventListener("keydown", onKeyDown, true);
      if (untrack(interactive) && trigger?.isConnected) trigger.focus({ preventScroll: true });
    };
  }, { schedule: true });
}

/** A standalone modal controls focus, background inertness, and app shortcuts. */
export function createModalFocusTrap(
  open: Accessor<boolean>,
  container: Accessor<HTMLElement | undefined | null>,
  options: SolidTrapOptions = {},
): void {
  const interactive = useResidentInteractive();
  const inertTarget =
    options.inertTarget ??
    (() => {
      const appRoot = document.getElementById("root");
      const modal = container();
      return appRoot && modal && !appRoot.contains(modal) ? appRoot : null;
    });
  createFocusTrap(open, container, { ...options, inertTarget });
  createEffect(
    () => open() && interactive() ? { element: container() } : undefined,
    (target) => target && (target.element ?? untrack(container)) ? claimShortcutBoundary() : undefined,
    { schedule: true },
  );
}

export function shellChromeInertTargets(): HTMLElement[] {
  return [
    ...document.querySelectorAll<HTMLElement>(
      ".den-shell-aside, .den-shell-stage",
    ),
  ];
}
