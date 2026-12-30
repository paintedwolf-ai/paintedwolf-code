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

export type SolidTrapOptions = Omit<FocusTrapOptions, "inertTarget" | "initialFocus"> & {
  inertTarget?: Accessor<HTMLElement | HTMLElement[] | null | undefined>;
  /** Preferred initial focus target; accessors resolve after DOM commit. */
  initialFocus?: HTMLElement | null | Accessor<HTMLElement | null | undefined>;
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
  resolveInertTarget: (element: HTMLElement) => HTMLElement | HTMLElement[] | null = () =>
    options.inertTarget?.() ?? null,
  claimScope?: () => () => void,
): void {
  const interactive = useResidentInteractive();
  createEffect(() => {
    if (!open() || !interactive()) return undefined;
    // Track reactive container and explicit inertTarget inputs in compute
    // while always resolving the committed connected element and live inert
    // targets after DOM commit.
    return {
      element: container(),
      inertTarget: options.inertTarget?.() ?? null,
    };
  }, (target) => {
    if (!target) return;
    const element = untrack(container);
    if (!element?.isConnected) return;
    const releaseScope = claimScope?.();
    const handle = activateFocusTrap(element, {
      onEscape: options.onEscape,
      returnFocus: options.returnFocus,
      fallbackFocus: options.fallbackFocus,
      initialFocus:
        typeof options.initialFocus === "function"
          ? untrack(options.initialFocus) ?? null
          : options.initialFocus,
      autoFocus: options.autoFocus,
      inertTarget: untrack(() => resolveInertTarget(element)),
    });
    return () => {
      releaseScope?.();
      handle.deactivate({
        restoreFocus: untrack(() => interactive() && (options.restoreFocus?.() ?? true)),
      });
    };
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
  createFocusTrap(open, container, options, undefined, claimOverlayScope);
}

/** Manages focus for a non-modal anchored popover. */
export function createAnchoredPopoverFocus(
  open: Accessor<boolean>,
  container: Accessor<HTMLElement | null | undefined>,
  options: AnchoredPopoverFocusOptions,
): void {
  const interactive = useResidentInteractive();
  createEffect(() => {
    if (!open() || !interactive()) return undefined;
    // Track reactive container and trigger inputs (e.g. switching directly
    // between sibling triggers without closing) while resolving live connected
    // nodes after DOM commit.
    return {
      element: container(),
      trigger: options.trigger(),
    };
  }, (target) => {
    if (!target) return;
    const element = untrack(container);
    if (!element?.isConnected) return;
    const trigger = untrack(options.trigger);
    let trapActive = true;
    const focusInitial = () => {
      if (!trapActive || !element.isConnected) return;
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
      trapActive = false;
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
  const resolveInertTarget = (modal: HTMLElement): HTMLElement | HTMLElement[] | null => {
    if (options.inertTarget) return options.inertTarget() ?? null;
    const appRoot = document.getElementById("root");
    return appRoot && modal.isConnected && !appRoot.contains(modal) ? appRoot : null;
  };
  createFocusTrap(open, container, options, resolveInertTarget, claimShortcutBoundary);
}

export function shellChromeInertTargets(): HTMLElement[] {
  return [
    ...document.querySelectorAll<HTMLElement>(
      ".den-shell-aside, .den-shell-stage",
    ),
  ];
}
