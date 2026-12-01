import { useTranscriptDisclosureStore } from "./disclosure-state.tsx";
import {
  Show,
  createContext,
  createSignal,
  createUniqueId,
  omit,
  useContext,
  type Accessor,
} from "solid-js";
import type { JSX } from "@solidjs/web";
import { useTranscriptViewport } from "../../stream/transcript-viewport.tsx";
import { webkitAtspiWorkaroundActive } from "../../../platform/desktop/webkit-atspi-workaround.ts";
import {
  animateHeightToggle,
  heightToggleDirectionFor,
  type HeightToggleDirection,
} from "../../../ui/height-toggle-motion.ts";
import { createDisclosureSummaryRef } from "../../../ui/disclosure-summary.ts";
import type { TranscriptDisclosureKey } from "./transcript-disclosure-key.ts";
import {
  isTranscriptDisclosureOpen,
  isTranscriptDisclosureShell,
  TRANSCRIPT_DISCLOSURE_LAYOUT_EVENT,
} from "./transcript-disclosure-shell.ts";

export { TRANSCRIPT_DISCLOSURE_LAYOUT_EVENT } from "./transcript-disclosure-shell.ts";

function notifyDisclosureLayout(shell: HTMLElement): void {
  shell.dispatchEvent(
    new Event(TRANSCRIPT_DISCLOSURE_LAYOUT_EVENT, { bubbles: true }),
  );
}

function setBodiesHidden(shell: HTMLElement, header: HTMLElement, hidden: boolean): void {
  for (const child of shell.children) {
    if (!(child instanceof HTMLElement) || child === header) continue;
    if (hidden) child.style.display = "none";
    else child.style.removeProperty("display");
  }
}

/** The shell's child that stays visible while the disclosure is closed. */
function disclosureHeader(toggle: HTMLElement): { shell: HTMLElement; header: HTMLElement } | null {
  let header = toggle;
  for (let parent = toggle.parentElement; parent; parent = parent.parentElement) {
    if (isTranscriptDisclosureShell(parent)) return { shell: parent, header };
    header = parent;
  }
  return null;
}

export function animateDisclosureHeight(
  shell: HTMLElement,
  header: HTMLElement,
  applyOpen: (next: boolean) => void,
  opts: {
    direction?: HeightToggleDirection;
    onSettled?: () => void;
  },
): void {
  const direction = opts.direction ?? heightToggleDirectionFor(shell, isTranscriptDisclosureOpen(shell));
  animateHeightToggle(shell, {
    direction,
    deferOpeningMeasurement: true,
    showBody: () => {
      setBodiesHidden(shell, header, false);
      applyOpen(true);
    },
    hideBody: () => setBodiesHidden(shell, header, true),
    closeBody: () => {
      const active = shell.ownerDocument.activeElement;
      if (active instanceof HTMLElement && shell.contains(active) && !header.contains(active)) {
        const toggle = header.matches("button")
          ? header
          : header.querySelector<HTMLElement>(".den-transcript-disclosure-toggle");
        toggle?.focus({ preventScroll: true });
      }
      applyOpen(false);
    },
    resetBodyVisibility: () => setBodiesHidden(shell, header, false),
    collapsedHeight: () => header.getBoundingClientRect().height,
    bodyStillOpen: () => isTranscriptDisclosureOpen(shell),
    onSettled: () => opts.onSettled?.(),
  });
  notifyDisclosureLayout(shell);
}

export type TranscriptDisclosure = {
  key: TranscriptDisclosureKey | undefined;
  open: Accessor<boolean>;
  /** Opened by a person; a Find or navigation reveal alone is not. */
  userOpen: Accessor<boolean>;
  /** Id of the panel the toggle controls. */
  panelId: string;
  /** Animates the disclosure that contains the clicked toggle. */
  onToggleClick: JSX.EventHandler<HTMLElement, MouseEvent>;
  applyOpen: (next: boolean) => void;
  revealTemporarily: () => () => void;
};

/** Keyless disclosures keep their own state; keyed ones share the transcript's open state. */
export function useTranscriptDisclosure(
  disclosureKey?: () => TranscriptDisclosureKey | undefined,
): TranscriptDisclosure {
  const viewport = useTranscriptViewport();
  const store = useTranscriptDisclosureStore() ?? viewport?.disclosures;
  const currentKey = () => disclosureKey?.();
  const [localOpen, setLocalOpen] = createSignal(false);
  const [localUserOpen, setLocalUserOpen] = createSignal(false);

  const open = () => {
    const key = currentKey();
    return key && store ? store.isOpen(key) : localOpen();
  };

  const userOpen = () => {
    const key = currentKey();
    return key && store ? store.isUserOpen(key) : localUserOpen();
  };

  const applyOpen = (next: boolean) => {
    const key = currentKey();
    if (key && store) store.setUserOpen(key, next);
    else {
      setLocalOpen(next);
      setLocalUserOpen(next);
    }
  };

  const revealTemporarily = (): (() => void) => {
    const key = currentKey();
    if (key && store) return store.acquire(key);
    if (localOpen()) return () => {};
    setLocalOpen(true);
    return () => setLocalOpen(false);
  };

  const onToggleClick: JSX.EventHandler<HTMLElement, MouseEvent> = (event) => {
    const found = disclosureHeader(event.currentTarget);
    if (!found) return;
    const { shell, header } = found;
    const direction = heightToggleDirectionFor(shell, open());
    const finishMotion = viewport?.beginDisclosureMotion(currentKey(), direction);
    animateDisclosureHeight(shell, header, applyOpen, {
      direction,
      onSettled: () => {
        notifyDisclosureLayout(shell);
        finishMotion?.();
      },
    });
  };

  return {
    get key() {
      return currentKey();
    },
    open,
    userOpen,
    panelId: createUniqueId(),
    onToggleClick,
    applyOpen,
    revealTemporarily,
  };
}

type ShellProps = Omit<JSX.HTMLAttributes<HTMLDivElement>, "ref"> & {
  disclosure: TranscriptDisclosure;
  ref?: (element: HTMLDivElement) => void;
};

/** A transcript card that opens and closes through its toggle. */
export function TranscriptDisclosureShell(props: ShellProps) {
  const local = props;
  const rest = omit(props, "disclosure", "ref", "children");
  return (
    <div
      {...rest}
      ref={(element) => local.ref?.(element)}
      data-transcript-disclosure=""
      data-disclosure-key={local.disclosure.key}
      data-expanded={local.disclosure.open() ? "true" : "false"}
    >
      {local.children}
    </div>
  );
}

/** Registers the toggle of the summary that holds it. */
const SummaryToggleContext = createContext<((toggle: HTMLElement) => void) | null>(null);

type SummaryProps = Omit<JSX.HTMLAttributes<HTMLDivElement>, "ref"> & { disclosure: TranscriptDisclosure };

/** A card header that holds its toggle beside other content; a click anywhere in it reaches the toggle. */
export function TranscriptDisclosureSummary(props: SummaryProps) {
  const local = props;
  const rest = omit(props, "disclosure", "children");
  const [toggle, setToggle] = createSignal<HTMLElement>();
  return (
    <SummaryToggleContext value={setToggle}>
      <div {...rest} ref={createDisclosureSummaryRef(toggle)}>
        {local.children}
      </div>
    </SummaryToggleContext>
  );
}

type ToggleProps = Omit<JSX.ButtonHTMLAttributes<HTMLButtonElement>, "ref" | "type" | "class"> & {
  disclosure: TranscriptDisclosure;
  ref?: (element: HTMLButtonElement) => void;
  class?: string;
};

/** The button that opens a transcript card; it is the card header unless a summary holds it. */
export function TranscriptDisclosureToggle(props: ToggleProps) {
  const local = props;
  const rest = omit(props, "disclosure", "ref", "class", "onClick", "children");
  const registerInSummary = useContext(SummaryToggleContext);
  const bindSummary = registerInSummary ? undefined : createDisclosureSummaryRef((element) => element);
  const classes = () =>
    ["den-transcript-disclosure-toggle", registerInSummary ? "" : "den-transcript-disclosure-header", local.class ?? ""]
      .filter(Boolean)
      .join(" ");
  return (
    <button
      {...rest}
      ref={(element) => {
        local.ref?.(element);
        if (registerInSummary) registerInSummary(element);
        else bindSummary?.(element);
      }}
      type="button"
      class={classes()}
      aria-expanded={local.disclosure.open() ? "true" : "false"}
      // The WebKitGTK AT-SPI workaround mounts the panel only while open.
      aria-controls={!webkitAtspiWorkaroundActive() || local.disclosure.open() ? local.disclosure.panelId : undefined}
      onClick={(event) => {
        if (typeof local.onClick === "function") local.onClick(event);
        else local.disclosure.onToggleClick(event);
      }}
    >
      {local.children}
    </button>
  );
}

type PanelProps = JSX.HTMLAttributes<HTMLDivElement> & { disclosure: TranscriptDisclosure };

/**
 * The content a transcript card reveals; hidden while the card is closed. Under the
 * WebKitGTK AT-SPI workaround it is mounted only while open instead.
 */
export function TranscriptDisclosurePanel(props: PanelProps) {
  const local = props;
  const rest = omit(props, "disclosure", "children");
  return (
    <Show
      when={webkitAtspiWorkaroundActive()}
      fallback={
        <div {...rest} id={local.disclosure.panelId} hidden={!local.disclosure.open()}>
          <Show when={local.disclosure.open()}>{local.children}</Show>
        </div>
      }
    >
      <Show when={local.disclosure.open()}>
        <div {...rest} id={local.disclosure.panelId}>
          {local.children}
        </div>
      </Show>
    </Show>
  );
}
