import { For, Show, onCleanup, untrack } from "solid-js";
import type { JSX } from "@solidjs/web";
import type { SplitPane } from "../../../shared/app-state-types.ts";
import { LAYOUT_BAND_SCALES, createLayoutBandRef, type BandScale } from "../../layout/layout-bands.ts";
import { WindowControls } from "./WindowControls.tsx";
import { windowEdgeAttributes, type WindowEdgeClaim } from "./window-edges.ts";

export type StageSplitHostProps = {
  splitLive: boolean;
  /** Whether each column currently holds content; an empty one collapses. */
  stageColumnOccupied: boolean;
  chatColumnOccupied: boolean;
  stageOnLeft: boolean;
  /**
   * The conversation column gives the stage the whole split. `preview` follows a
   * divider drag and keeps the divider under the pointer; `hidden` is committed.
   */
  contextHidden?: boolean;
  conversationHidden?: "preview" | "hidden" | null;
  /**
   * Column the stylesheet keeps once the host band reports too little room for
   * both. Declared from preferences; the width that triggers it is measured.
   */
  narrowSurvivor: SplitPane;
  /** Effective conversation column width, including drag preview. */
  chatWidthPx: number;
  washed: boolean;
  stageColDual: boolean;
  chatColDual: boolean;
  /** The measured width, unrounded: its reader decides like the stylesheet bands do. */
  onWidth?: (width: number) => void;
  /** Marks stage focus on pointer or focus entry. */
  onStageEnter: () => void;
  /** Marks chat focus on pointer or focus entry. */
  onChatEnter: () => void;
  stageColumn: JSX.Element;
  chatColumn: JSX.Element;
  divider: JSX.Element;
  /** The session drawer; the stylesheet lays it over the column on screen. */
  drawer: JSX.Element;
  /** The window edge an open drawer holds. */
  drawerEdges: readonly WindowEdgeClaim[];
};

/** Split host with stable stage and chat columns. */
export function StageSplitHost(props: StageSplitHostProps) {
  const bindHostBand = createLayoutBandRef(LAYOUT_BAND_SCALES.stageHost);
  let stopMeasuringHost: (() => void) | undefined;
  onCleanup(() => stopMeasuringHost?.());
  const measureHost = (el: HTMLDivElement) => {
    bindHostBand(el);
    stopMeasuringHost?.();
    stopMeasuringHost = undefined;
    if (!untrack(() => props.onWidth)) return;
    let applied: number | undefined;
    let pending: number | undefined;
    let publishFrame: number | undefined;
    const publish = (width: number) => {
      if (width === applied) return;
      applied = width;
      untrack(() => props.onWidth?.(width));
    };
    const schedulePublish = (width: number) => {
      pending = width;
      if (publishFrame !== undefined) return;
      publishFrame = requestAnimationFrame(() => {
        publishFrame = undefined;
        if (pending === undefined) return;
        const next = pending;
        pending = undefined;
        publish(next);
      });
    };
    const observer = new ResizeObserver((entries) => {
      const box = entries[entries.length - 1]?.contentRect;
      if (!box) return;
      schedulePublish(Number.isFinite(box.width) ? box.width : 0);
    });
    observer.observe(el);
    stopMeasuringHost = () => {
      observer.disconnect();
      if (publishFrame !== undefined) cancelAnimationFrame(publishFrame);
    };
    publish(el.getBoundingClientRect().width);
  };

  const columnRef = (scale: BandScale, enter: () => void) => {
    const bindBand = createLayoutBandRef(scale);
    let column: HTMLDivElement | undefined;
    const detach = () => column?.removeEventListener("pointerdown", enter, true);
    onCleanup(detach);
    return (el: HTMLDivElement) => {
      detach();
      bindBand(el);
      column = el;
      el.addEventListener("pointerdown", enter, true);
    };
  };
  const bindStage = columnRef(LAYOUT_BAND_SCALES.stageColumn, () => props.onStageEnter());
  const bindChat = columnRef(LAYOUT_BAND_SCALES.chatColumn, () => props.onChatEnter());

  const stageCol = () => (
    <div
      ref={bindStage}
      class={["den-split-col den-split-col--stage", { "den-split-col--dual": props.stageColDual }]}
      data-testid="split-col-stage"
      aria-label="Stage"
      aria-hidden={props.splitLive && props.contextHidden ? "true" : undefined}
      inert={props.splitLive && props.contextHidden ? true : undefined}
      onFocusIn={props.onStageEnter}
    >
      {props.stageColumn}
    </div>
  );

  const conversationHidden = () =>
    props.splitLive ? (props.conversationHidden ?? null) : null;
  // Mounted but out of reach, like the collapsed sidebar.
  const chatColOut = () => conversationHidden() === "hidden";

  // The column stays an unnamed generic container; the transcript log inside names the
  // conversation. WebKitGTK aborts a screen reader's text query on this column when it
  // is exposed as its own named object.
  const chatCol = () => (
    <div
      ref={bindChat}
      class={["den-split-col den-split-col--chat", { "den-split-col--dual": props.chatColDual }]}
      data-testid="split-col-chat"
      aria-hidden={chatColOut() ? "true" : undefined}
      inert={chatColOut() ? true : undefined}
      onFocusIn={props.onChatEnter}
    >
      {props.chatColumn}
    </div>
  );

  return (
    <div
      ref={measureHost}
      class={["den-shell-stage-host", {
        "den-shell-stage-host--washed": props.washed,
        "den-shell-stage-host--split": props.splitLive,
        "den-shell-stage-host--handoff":
          !props.splitLive &&
          props.stageColumnOccupied &&
          props.chatColumnOccupied,
      }]}
      data-stage-leading={props.splitLive ? String(props.stageOnLeft) : undefined}
      data-context-hidden={props.splitLive && props.contextHidden ? "hidden" : undefined}
      data-conversation-hidden={conversationHidden() ?? undefined}
      data-narrow-survivor={props.splitLive ? props.narrowSurvivor : undefined}
      style={
        props.splitLive
          ? {
              "--den-split-chat-w": `${props.chatWidthPx}px`,
            }
          : undefined
      }
      data-stage-occupied={String(props.stageColumnOccupied)}
      data-chat-occupied={String(props.chatColumnOccupied)}
      data-testid="shell-stage-host"
    >
      <div class="den-shell-stage-wash den-stage-wash-fill" aria-hidden="true" />
      {/* Mounted columns preserve view state. */}
      {stageCol()}
      <Show when={props.splitLive}>{props.divider}</Show>
      {chatCol()}
      <div class="den-session-drawer-layer" {...windowEdgeAttributes(props.drawerEdges[0])}>
        {props.drawer}
        <For each={props.drawerEdges}>{(claim) => <WindowControls {...claim} />}</For>
      </div>
    </div>
  );
}
