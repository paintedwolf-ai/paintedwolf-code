import { createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import { widenWindowBy, windowGeometryClaimPending } from "../../platform/windows/window-chrome.ts";
import type { WindowSubject } from "../../platform/windows/window-subject.ts";
import {
  hiddenSplitPanePref,
  commitHiddenSplitPane,
  commitNavCollapsedPref,
  conversationHidePreviewed,
  effectiveNavWidthPx,
  layoutViewportWidthPx,
  narrowSurvivorPref,
  navCollapsedPref,
  navHidePreviewed,
  requestedChatWidthPx,
  preferredNavWidthPx,
  setSplitFocusRegion,
  splitOrderPref,
  workspaceOrientationPref,
} from "../../shell/workspace-layout.ts";
import { createSplitPaneVisibility } from "../../shell/split-pane-visibility.ts";
import { createPaneVisibilityIntent } from "../../shell/pane-visibility-intent.ts";
import { shouldAutomaticallyCollapseNav, stageOpenWindowDeficitPx, workspaceStageFloorPx } from "../../shell/responsive-collapse.ts";
import { createWindowClaim } from "../../shell/window-claim.ts";
import { workspacePaneOrder } from "../../shell/workspace-pane-order.ts";
import {
  CHAT_COL_MIN,
  DEFAULT_SPLIT_COMPANION,
  splitColumnsOnScreen,
  type SplitColumnsOnScreen,
} from "../../shell/stage-placement.ts";
import { focusRegion } from "../../shortcuts/focus-region.ts";
import { setStageShown, startViewReporter } from "../../shell/view-report.ts";
import type { ChatTabRailProps } from "../nav/ChatTabRail.tsx";
import {
  windowEdgeClaims as claimWindowEdges,
  type WindowEdgeHost,
  type WindowEdgeLayout,
} from "./window-edges.ts";
import type { StageEdgePanes } from "../nav/StageEdgeControls.tsx";
import { stageLabelFor } from "../stage/stage-registry.tsx";
import type { ContextNavItemId } from "../../../shared/shell-vocabulary.generated.ts";

type PaneVisibilityDependencies = {
  windowSubject: WindowSubject | null;
  /** The stage column resolves to a split this frame. */
  splitLive: () => boolean;
  /** The split the window presents, which trails `splitLive` through a handoff. */
  presentedSplitLive: () => boolean;
  presentedStageId: () => ContextNavItemId | null;
  /** The stage column holds content; otherwise a lone column is the chat. */
  stageColumnOccupied: () => boolean;
  /** The session drawer covers the trailing side of the column on screen. */
  sessionDrawerOpen: () => boolean;
  /** Which split columns are legible on screen; defaults to viewport width. */
  splitColumns?: () => SplitColumnsOnScreen;
};

export type ShellPaneVisibility = ReturnType<typeof createShellPaneVisibility>;

/** Pane visibility shares width claims with the controls that reopen each pane. */
export function createShellPaneVisibility({ windowSubject, splitLive, presentedSplitLive,
  presentedStageId, stageColumnOccupied, sessionDrawerOpen, splitColumns }: PaneVisibilityDependencies) {
  const [fileWindowNavCollapsed, setFileWindowNavCollapsed] = createSignal(
    windowSubject?.kind === "file",
  );
  const [navAutomaticallyCollapsed, setNavAutomaticallyCollapsed] =
    createSignal(false);
  const windowNavUserCollapsed = createMemo(() =>
    windowSubject?.kind === "file"
      ? fileWindowNavCollapsed()
      : navCollapsedPref());
  const windowNavCollapsed = () =>
    windowNavUserCollapsed() || navAutomaticallyCollapsed();
  const setWindowNavCollapsed = (collapsed: boolean) =>
    windowSubject?.kind === "file"
      ? setFileWindowNavCollapsed(collapsed)
      : commitNavCollapsedPref(collapsed);
  /** Nav slot width; declared on each reader (`inherits: false` in global.css). */
  const navSlotWidthCss = () =>
    windowNavCollapsed() || navHidePreviewed()
      ? "0px"
      : `${effectiveNavWidthPx()}px`;

  const responsiveStageFloorPx = () =>
    presentedSplitLive() && hiddenSplitPanePref() === "stage" ? CHAT_COL_MIN : workspaceStageFloorPx({
      splitLive: presentedSplitLive(),
      stageId: presentedStageId(),
    });

  // Shell creates the pane controller before it binds residency.
  const [layoutReady, setLayoutReady] = createSignal(false);
  createEffect(() => undefined, () => { setLayoutReady(true); }, { schedule: true });
  // Preference object replacement is not a change to the pane's actual fit.
  const fitNavWidthPx = createMemo(preferredNavWidthPx);
  const fitStageFloorPx = createMemo(() => layoutReady() ? responsiveStageFloorPx() : 0);
  const fitSplitColumns = createMemo(() => layoutReady() && presentedSplitLive() && hiddenSplitPanePref() === null);
  const fitChatWidthPx = createMemo(requestedChatWidthPx);
  let navWasAutomaticallyCollapsed = false;
  createEffect(windowNavUserCollapsed, (collapsed) => {
    if (collapsed) {
      navWasAutomaticallyCollapsed = false;
      setNavAutomaticallyCollapsed(false);
    }
  });
  createEffect(() => layoutReady() ? {
    viewportWidthPx: layoutViewportWidthPx(),
    navWidthPx: fitNavWidthPx(),
    stageMinWidthPx: fitStageFloorPx(),
    splitColumns: fitSplitColumns(),
    chatWidthPx: fitChatWidthPx(),
    claiming: windowGeometryClaimPending(),
  } : null, (fit) => {
    if (!fit) return;
    if (untrack(windowNavUserCollapsed)) {
      navWasAutomaticallyCollapsed = false;
      setNavAutomaticallyCollapsed(false);
      return;
    }
    // Pending window size suspends collapse recalculation.
    if (fit.claiming) return;
    const shouldCollapse = shouldAutomaticallyCollapseNav({
      ...fit,
      automaticCollapsed: navWasAutomaticallyCollapsed,
    });
    const automatic = windowSubject == null && shouldCollapse;
    navWasAutomaticallyCollapsed = automatic;
    setNavAutomaticallyCollapsed(automatic);
  });

  const {
    show: showWindowNav,
    hide: hideWindowNav,
    toggle: toggleWindowNav,
  } = createPaneVisibilityIntent({
    collapsed: windowNavCollapsed,
    widen: () =>
      widenWindowBy(
        stageOpenWindowDeficitPx({
          viewportWidthPx: layoutViewportWidthPx(),
          navWidthPx: preferredNavWidthPx(),
          countNavWidth: true,
          stageMinWidthPx: responsiveStageFloorPx(),
          splitColumns: splitLive() && hiddenSplitPanePref() === null,
          chatWidthPx: requestedChatWidthPx(),
        }),
      ),
    paintOpen: () => {
      navWasAutomaticallyCollapsed = false;
      setNavAutomaticallyCollapsed(false);
      setWindowNavCollapsed(false);
    },
    paintClosed: () => {
      navWasAutomaticallyCollapsed = false;
      setNavAutomaticallyCollapsed(false);
      setWindowNavCollapsed(true);
    },
  });

  /** Split width includes the current columns and visible sidebar. */
  const splitFitDeficitPx = () =>
    windowSubject != null
      ? 0
      : stageOpenWindowDeficitPx({
          viewportWidthPx: layoutViewportWidthPx(),
          navWidthPx: preferredNavWidthPx(),
          countNavWidth: !windowNavCollapsed(),
          stageMinWidthPx: workspaceStageFloorPx({ splitLive: true, stageId: presentedStageId() }),
          splitColumns: true,
          chatWidthPx: requestedChatWidthPx(),
        });

  const splitVisibility = createSplitPaneVisibility({
    hidden: hiddenSplitPanePref,
    widen: () => widenWindowBy(splitFitDeficitPx()),
    commit: commitHiddenSplitPane,
    onHide: (pane) => {
      setSplitFocusRegion(pane === "stage" ? "chat" : "stage");
      queueMicrotask(() => focusRegion(pane === "stage" ? "composer" : "context"));
    },
  });
  const showConversation = () => splitVisibility.show("conversation");
  const hideConversation = () => splitVisibility.hide("conversation");
  const toggleConversation = () => splitVisibility.toggle("conversation");
  const showContext = () => splitVisibility.show("stage");
  const hideContext = () => splitVisibility.hide("stage");
  const toggleContext = () => splitVisibility.toggle("stage");
  const contextHidden = () => presentedSplitLive() && hiddenSplitPanePref() === "stage";
  const resolvedSplitColumns = () =>
    splitColumns
      ? splitColumns()
      : splitColumnsOnScreen({
          splitLive: presentedSplitLive(),
          hidden: hiddenSplitPanePref(),
          hostWidthPx: layoutViewportWidthPx(),
          narrowSurvivor: narrowSurvivorPref(),
        });
  createEffect(() => layoutReady() && stageColumnOccupied() && resolvedSplitColumns().stage, setStageShown);
  onCleanup(startViewReporter());

  // Both seam controls share one claim, and therefore its refusals.
  const splitFitClaim = createWindowClaim({
    deficitPx: splitFitDeficitPx,
    rearmOn: layoutViewportWidthPx,
  });

  /** An explicit request to see the conversation shows a split's hidden column. */
  const revealConversation = (): Promise<boolean> =>
    splitLive() && (hiddenSplitPanePref() === "conversation")
      ? showConversation()
      : Promise.resolve(true);

  /** The split's conversation, hidden or following a divider drag toward hidden. */
  const conversationHidden = (): "preview" | "hidden" | null => {
    if (!presentedSplitLive()) return null;
    if (hiddenSplitPanePref() === "conversation") return "hidden";
    return conversationHidePreviewed() ? "preview" : null;
  };

  const order = () => workspacePaneOrder(workspaceOrientationPref(), splitOrderPref());
  const stageIsLeading = () => !presentedSplitLive() || order().stageOnLeft;
  const navTouchesChat = () => !presentedSplitLive() || contextHidden() || order().chatBesideNav;
  const navSide = () => order().navSide;
  const conversationSide = () => order().conversationSide;
  /** The layout facts every window edge decision reads. */
  const windowEdgeLayout = (): WindowEdgeLayout => ({
    navSide: windowNavCollapsed() ? null : navSide(),
    split: presentedSplitLive(),
    stageOccupied: stageColumnOccupied(),
    contextHidden: contextHidden(),
    conversationHidden: conversationHidden() === "hidden",
    stageSide: order().stageOnLeft ? "left" : "right",
    narrowSurvivor: narrowSurvivorPref() === "stage" ? "stage" : "chat",
    drawerSide: sessionDrawerOpen() ? (workspaceOrientationPref() === "mirrored" ? "left" : "right") : null,
  });
  /** One surface's claims on the window edges that carry controls. */
  const windowEdgeClaims = (host: WindowEdgeHost) => claimWindowEdges(host, windowEdgeLayout());

  /** Hidden panes reopen from the stage title bar's window edges. */
  const stageEdges = (conversationAttention: StageEdgePanes["conversation"]["attention"]): StageEdgePanes => ({
    nav: {
      collapsed: windowNavCollapsed(),
      automatic: navAutomaticallyCollapsed(),
      onlyWhenNarrow: presentedSplitLive() && navTouchesChat() && conversationHidden() !== "hidden",
      side: navSide(),
      onExpand: () => void showWindowNav(),
    },
    context: presentedSplitLive() && hiddenSplitPanePref() === null ? { side: order().stageOnLeft ? "left" : "right", onHide: hideContext } : undefined,
    conversation: {
      collapsed: conversationHidden() === "hidden",
      side: conversationSide(),
      attention: conversationAttention,
      onExpand: () => void showConversation(),
      hiddenWhenNarrow:
        presentedSplitLive() &&
        hiddenSplitPanePref() === null &&
        narrowSurvivorPref() === "stage",
      onWiden: splitFitClaim.claim,
      widenRefusals: splitFitClaim.refusals,
    },
  });

  /** A showing split conversation hides, or claims width for its stage, from its seam. */
  const conversationSeam = (): ChatTabRailProps["conversationSeam"] =>
    presentedSplitLive() && hiddenSplitPanePref() !== "conversation"
      ? {
          side: conversationSide(),
          contextHidden: contextHidden(),
          onRestoreContext: () => void showContext(),
          onHide: hideConversation,
          stageLabel: stageLabelFor(presentedStageId() ?? DEFAULT_SPLIT_COMPANION),
          onWidenForStage: splitFitClaim.claim,
          widenRefusals: splitFitClaim.refusals,
        }
      : undefined;

  return {
    windowNavUserCollapsed, windowNavCollapsed, navAutomaticallyCollapsed, navSlotWidthCss,
    showWindowNav, hideWindowNav, toggleWindowNav,
    showConversation, hideConversation, toggleConversation, revealConversation, splitFitClaim,
    showContext, hideContext, toggleContext, contextHidden,
    conversationHidden, stageIsLeading, navTouchesChat, navSide, conversationSide,
    stageEdges, conversationSeam, windowEdgeClaims,
  };
}
