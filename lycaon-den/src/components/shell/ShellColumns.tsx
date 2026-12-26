import { For, Show, onCleanup } from "solid-js";
import type { JSX } from "@solidjs/web";
import type { OpenWorkerOptions } from "../../chat/worker/workers-model.ts";
import { tauriDragRegionProps } from "../../platform/runtime.ts";
import type { StageTabRail as StageTabRailState } from "../../shell/stage-tab-rail.ts";
import type { ActiveChat } from "../../shell/stage-scope.ts";
import {
  isRegionEntry,
  regionEntryTarget,
  registerFocusRegion,
  releaseFocusRegion,
} from "../../shortcuts/focus-region.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { chromeProps } from "../../styling/ui-chrome.ts";
import type { Preparation } from "../../ui/presentation.ts";
import {
  parseChatSessionKey, parseLaunchSurfaceKey, type ResidentPresence, type ResidentStack,
} from "../../ui/resident-surfaces.ts";
import type { TabId } from "../chatview/tabs.ts";
import { LaunchConversation } from "../home/LaunchConversation.tsx";
import type { StageEdgePanes } from "../nav/StageEdgeControls.tsx";
import { StageTabRail } from "../nav/StageTabRail.tsx";
import { ShowLatest } from "../primitives/ShowLatest.tsx";
import { ResidentSurface } from "./ResidentSurface.tsx";
import { SessionDrawer, type SessionDrawerProps } from "./SessionDrawer.tsx";
import type { HomeLaunchController } from "./home-launch-controller.ts";
import { ShellHeaderTitlebar } from "./ShellHeaderTitlebar.tsx";
import { StageBackChip, type StageBack } from "./StageBackChip.tsx";
import { StageErrorBoundary } from "./StageErrorBoundary.tsx";
import { nativeWindowEdgeAttributes, type WindowEdgeClaim } from "./window-edges.ts";
import type { ContextNavItemId } from "../../../shared/shell-vocabulary.generated.ts";

/** Entering a stage lands in its editor, then the files tree, then its first control. */
const STAGE_ENTRY_PRIORITY = [
  ".cm-content",
  ".den-files-tree__label[tabindex='0']",
  ".den-files-tree__label",
  "input",
  "button",
  "[tabindex='0']",
] as const;

type ShellStageColumnProps = {
  /** Retained surfaces keep the column mounted during handoff. */
  occupied: boolean;
  stageId: ContextNavItemId | null;
  stack: ResidentStack;
  back: StageBack | null;
  edges: StageEdgePanes;
  windowEdges: readonly WindowEdgeClaim[];
  appStore: AppStore;
  sessionTabs: StageTabRailState<TabId> & { showConversation: () => void };
  workers: {
    selectedWorkerId: () => string | null;
    openWorkers: (workerId?: string, opts?: OpenWorkerOptions) => void;
    worklogOpen: () => boolean;
    openWorklog: () => void;
  };
  notifications: JSX.Element | null;
  waitingVisible: boolean;
  preparation: Preparation | undefined;
  onReady: (key: string, generation?: number) => void;
  children: (surfaceKey: string) => JSX.Element;
};

export function ShellStageColumn(props: ShellStageColumnProps) {
  return (
    <Show when={props.occupied || props.stack.keys().length > 0}>
      <MountedShellStageColumn {...props} />
    </Show>
  );
}

function MountedShellStageColumn(props: ShellStageColumnProps) {
  const focusClaim = {};
  onCleanup(() => releaseFocusRegion("context", focusClaim));
  const sessionTabs = {
    present: () => props.sessionTabs.sessionId() != null,
    children: () => (
      <ShowLatest when={props.sessionTabs.sessionId()} by={(sessionId) => sessionId}>
        {(sessionId) => (
          <StageTabRail
            appStore={props.appStore}
            sessionId={sessionId()}
            selectedWorkerId={props.workers.selectedWorkerId()}
            onOpenWorker={props.workers.openWorkers}
            worklogOpen={props.workers.worklogOpen()}
            onOpenWorklog={props.workers.openWorklog}
            openTab={props.sessionTabs.openTab()}
            onSelectTab={props.sessionTabs.selectTab}
            onShowConversation={props.sessionTabs.showConversation}
          />
        )}
      </ShowLatest>
    ),
  };
  return (
    <div
      class="den-shell-stage--pane den-shell-stage"
      data-stage={props.stageId}
      tabindex="-1"
      ref={(el) => registerFocusRegion("context", el, focusClaim)}
      onFocus={(event) => {
        const el = event.currentTarget;
        if (!isRegionEntry(el)) return;
        // Stage content, never the title-bar chrome above it.
        const main = el.querySelector<HTMLElement>(":scope > .den-shell-main");
        if (main) regionEntryTarget(main, STAGE_ENTRY_PRIORITY)?.focus();
      }}
    >
      <header
        class="den-shell-header"
        {...nativeWindowEdgeAttributes(props.windowEdges)}
        {...chromeProps()}
        {...tauriDragRegionProps()}
      >
        {/* Title-bar restore controls preserve the stage position. */}
        <ShellHeaderTitlebar
          back={props.back}
          edges={props.edges}
          windowEdges={props.windowEdges}
          sessionTabs={sessionTabs}
        />
      </header>
      <main class="den-shell-main" aria-label="Stage">
        {props.notifications}
        <div class="den-resident-host">
          <For each={props.stack.keys()}>
            {(key) => (
              <ResidentSurface
                surfaceKey={key}
                presence={props.stack.presence(key)}
                retained={
                  props.stack.pending() !== null &&
                  props.stack.presence(key) === "active"
                }
                onReady={props.onReady}
                onWithdrawn={props.stack.withdraw}
                waitingVisible={props.waitingVisible}
                preparation={props.preparation}
              >
                <StageErrorBoundary stage={`stage:${key}`}>
                  {props.children(key)}
                </StageErrorBoundary>
              </ResidentSurface>
            )}
          </For>
        </div>
      </main>
    </div>
  );
}

export function ShellChatColumn(props: {
  stack: ResidentStack;
  sourceBack: StageBack | null;
  /** Keeps the active chat painted while its replacement prepares. */
  stageOpening: boolean;
  preparation: (projectId: string) => Preparation;
  chatPayloadAvailable?: (chat: ActiveChat) => boolean;
  homeLaunch: HomeLaunchController;
  onOpenProviders: () => void;
  children: (chat: ActiveChat, presence: () => ResidentPresence) => JSX.Element;
}) {
  return (
    <>
      <ShowLatest when={props.sourceBack}>{back => <div class="files-source-return"><StageBackChip back={back()} /></div>}</ShowLatest>
      <div class="den-resident-host">
        <For each={props.stack.keys()}>
          {(key) => {
            const launchId = parseLaunchSurfaceKey(key);
            if (launchId) {
              return (
                <ResidentSurface
                  surfaceKey={key}
                  presence={props.stack.presence(key)}
                  onReady={props.stack.markReady}
                  onWithdrawn={props.stack.withdraw}
                >
                  <LaunchConversation launchId={launchId} controller={props.homeLaunch} onOpenProviders={props.onOpenProviders} />
                </ResidentSurface>
              );
            }
            const chat = parseChatSessionKey(key);
            if (!chat) return null;
            return (
              <ResidentSurface
                surfaceKey={key}
                presence={props.stack.presence(key)}
                payloadAvailable={props.chatPayloadAvailable?.(chat)}
                retained={
                  props.stack.presence(key) === "active" &&
                  (props.stack.pending() !== null || props.stageOpening)
                }
                onReady={props.stack.markReady}
                onWithdrawn={props.stack.withdraw}
                preparation={props.preparation(chat.projectId)}
              >
                {props.children(chat, () => props.stack.presence(key))}
              </ResidentSurface>
            );
          }}
        </For>
      </div>
    </>
  );
}

type SessionDrawerHostProps = Omit<SessionDrawerProps, "projectId" | "sessionId"> & {
  /** The chat the drawer belongs to; none mounts nothing. */
  chat: ActiveChat | null | undefined;
};

/** The session's drawer, kept mounted so worker transcripts stay warm while it is closed. */
export function ShellSessionDrawerHost(props: SessionDrawerHostProps) {
  return (
    <ShowLatest when={props.chat} by={(chat) => chat.sessionId}>
      {(chat) => <SessionDrawer {...props} projectId={chat().projectId} sessionId={chat().sessionId} />}
    </ShowLatest>
  );
}
