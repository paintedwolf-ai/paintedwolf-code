import { createShellOnboarding } from "./shell-onboarding.tsx";
import { createShellSessionDrawer } from "./shell-session-drawer.ts";
import { createShellPaneVisibility } from "./shell-pane-visibility.ts";
import { type ShellScope } from "./shell-scope.ts";
import { type LycaonClient } from "../../api/client.ts";
import { For, Show, createSignal } from "solid-js";
import type { JSX } from "@solidjs/web";
import { ChatTabChromeProvider } from "../../chat/composer/chat-tab-chrome.tsx";
import { coordinatorModelVisionSupport } from "../../chat/composer/composer-vision.ts";
import { hasSpendRecoveryDraft } from "../../chat/recovery/spend-ceiling-recovery.ts";
import { isAnySessionActivityLive } from "../../chat/session/session-activity.ts";
import { hasSharedNotices, selectSessionNotices } from "../../notices/notice-select.ts";
import { type NoticeStore } from "../../notices/notice-store.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { tauriDragRegionProps } from "../../platform/runtime.ts";
import { createVerifyTestSuggestion } from "../../settings/extensions/verify-test-suggestion.ts";
import { type ActiveChat } from "../../shell/stage-scope.ts";
import { type CostStore } from "../../store/cost-store.ts";
import { type SettingsStore } from "../../store/settings-store.ts";
import { chromeProps } from "../../styling/ui-chrome.ts";
import { ChatView } from "../chatview/ChatView.tsx";
import { DraftPromoteBanner } from "../home/DraftPromoteBanner.tsx";
import { NoFolderBanner } from "../home/NoFolderBanner.tsx";
import { ChatTabRail } from "../nav/ChatTabRail.tsx";
import { ChatTopChromeStack } from "../nav/ChatTopChromeStack.tsx";
import { NoProviderCard } from "../NoProviderCard.tsx";
import { NoticeRail } from "../NoticeRail.tsx";
import {
  SpendCeilingApproachingNudge,
  spendCeilingApproachingVisible,
} from "../SpendCeilingApproachingNudge.tsx";
import {
  SpendCeilingReachedNudge,
  spendCeilingReachedNotice,
} from "../SpendCeilingReachedNudge.tsx";
import { VerifyTestNudge } from "../VerifyTestNudge.tsx";
import { createWatchProposalSlot } from "../watches/WatchProposalStack.tsx";
import { ChromeDragSurface } from "./ChromeDragSurface.tsx";
import { WindowControls } from "./WindowControls.tsx";
import { nativeWindowEdgeAttributes } from "./window-edges.ts";
import {
  SessionProtectionBanners,
  sessionProtectionPresent,
  type ProtectionBannerId,
} from "./SessionProtectionBanners.tsx";
import { StageErrorBoundary } from "./StageErrorBoundary.tsx";
import { type ShellChatActions } from "./shell-chat-actions.ts";

type Props = Pick<ShellScope, "shell" | "appStore" | "recents" | "projects"> & {
  chat: ActiveChat;
  pending: () => boolean;
  surfaceActive: () => boolean;
  /** The store holds this chat's session. */
  sessionPresented: () => boolean;
  settingsStore: SettingsStore;
  costStore: CostStore;
  notices: NoticeStore;
  sessionDrawer: Pick<
    ReturnType<typeof createShellSessionDrawer>,
    | "selectedWorkerId"
    | "worklogOpen"
    | "openWorklog"
    | "openWorkers"
  >;
  panes: Pick<
    ReturnType<typeof createShellPaneVisibility>,
    | "windowNavCollapsed"
    | "navTouchesChat"
    | "navAutomaticallyCollapsed"
    | "contextHidden"
    | "navSide"
    | "showWindowNav"
    | "conversationSeam"
    | "windowEdgeClaims"
  >;
  actions: ShellChatActions;
  onboarding: Pick<ReturnType<typeof createShellOnboarding>, "showNoProviderBanner" | "providerGap">;
  projectDirForChat: () => string;
  splitLive: () => boolean;
  notificationStack: () => JSX.Element;
  showPromoteNudge: () => boolean;
  showNoFolderBanner: () => boolean;
  onPromote: (projectId: string) => void;
  dismissDraftPromoteBanner: (projectId: string) => void;
  dismissNoFolderBanner: (projectId: string) => void;
  addFolderToActiveProject: () => Promise<unknown>;
  onOpenBudgets: () => void;
  onOpenProviders: () => void;
  onOpenTests: () => void;
  onOpenFiles: () => void;
};

export function ChatWorkspace(props: Props) {
  const layer = props;
  const {
    projectDirForChat,
    splitLive,
    notificationStack,
    showPromoteNudge,
    showNoFolderBanner,
    dismissDraftPromoteBanner,
    dismissNoFolderBanner,
    addFolderToActiveProject,
  } = props;
  const {
    selectedWorkerId,
    worklogOpen,
    openWorklog,
    openWorkers,
  } = props.sessionDrawer;
  const {
    windowNavCollapsed,
    navTouchesChat,
    navAutomaticallyCollapsed,
    contextHidden,
    navSide,
    showWindowNav,
    conversationSeam,
    windowEdgeClaims,
  } = props.panes;
  /** The conversation's claim on one window edge's drawn controls, inside its tab rail. */
  const chatWindowControls = (side: "left" | "right") => (
    <For each={windowEdgeClaims("chat").filter((claim) => claim.side === side)}>
      {(claim) => <WindowControls {...claim} />}
    </For>
  );
  const { sendPrompt, stopChat, resumeSpendLimitedChat } = props.actions;
  const { showNoProviderBanner, providerGap } = props.onboarding;
  const noticeIndex = () => props.notices.index();
  const connectedClient = () => props.appStore.state.sidecarStatus === "connected" ? getLycaonClient() : null;
  const openBudgetsSettings = props.onOpenBudgets;
  const openProvidersSettings = props.onOpenProviders;
  const openMoveDialog = props.onPromote;
  const chatTopDock = (chat: ActiveChat) => {
    const [dismissedProtection, setDismissedProtection] = createSignal<
      Partial<Record<ProtectionBannerId, boolean>>
    >({});
    const [providerDismissed, setProviderDismissed] = createSignal(false);
    const protection = () => {
      const sess = props.appStore.state.currentSession;
      if (!sess || sess.id !== chat.sessionId) return undefined;
      return sess.ui?.protection;
    };
    const spendLimits = () =>
      props.settingsStore.state.effectiveLimits?.projectId === chat.projectId
        ? props.settingsStore.state.effectiveLimits.limits
        : props.settingsStore.state.limits ?? null;
    /** The nudges read this prop when a raise starts, which is when the answer's place is captured. */
    const updateSpendLimits = (client: LycaonClient) => {
      const answer = props.settingsStore.capture();
      return (update: import("../../settings/budgets/spend-ceiling-actions.ts").SpendCeilingUpdate) => {
        if (update.scope === "project") {
          answer.setEffectiveLimits(chat.projectId, update.limits);
          return;
        }
        answer.setLimits(update.limits);
        void client.getLimitsSettings(chat.projectId).then((limits) => {
          props.settingsStore.actions.setEffectiveLimits(chat.projectId, limits);
        });
      };
    };
    const verify = createVerifyTestSuggestion({
      client: connectedClient,
      appStore: props.appStore,
      projectId: () => chat.projectId,
    });
    const proposalSlot = createWatchProposalSlot({
      sessionId: () => chat.sessionId,
      projectId: () => chat.projectId,
      client: connectedClient,
      announceLive: () => !isAnySessionActivityLive(props.appStore),
    });
    return (
      <ChatTopChromeStack
        session={{
          present: () =>
            selectSessionNotices(noticeIndex(), chat.sessionId).length > 0,
          children: () => (
            <NoticeRail
              notices={selectSessionNotices(noticeIndex(), chat.sessionId)}
              onDismiss={(id) => props.notices.dismiss(id)}
              announceLive={!isAnySessionActivityLive(props.appStore)}
            />
          ),
        }}
        spend={{
          present: () =>
            spendCeilingReachedNotice(props.notices, chat.sessionId) != null ||
            spendCeilingApproachingVisible({
              sessionId: chat.sessionId,
              limits: spendLimits(),
              summary: props.costStore.state.session,
            }),
          children: () => (
            <Show when={connectedClient()} keyed>
              {(client) => (
                <>
                  <SpendCeilingReachedNudge
                    client={client}
                    notices={props.notices}
                    sessionId={chat.sessionId}
                    projectId={chat.projectId}
                    spentUsd={
                      props.costStore.state.session?.estimated_nano_usd != null
                        ? props.costStore.state.session.estimated_nano_usd / 1e9
                        : undefined
                    }
                    hasUnsentContent={hasSpendRecoveryDraft(chat.sessionId)}
                    onOpenBudgets={openBudgetsSettings}
                    onResume={() => resumeSpendLimitedChat(chat)}
                    onLimitsUpdated={updateSpendLimits(client)}
                  />
                  <SpendCeilingApproachingNudge
                    client={client}
                    sessionId={chat.sessionId}
                    projectId={chat.projectId}
                    summary={props.costStore.state.session}
                    limits={spendLimits()}
                    onLimitsUpdated={updateSpendLimits(client)}
                    onOpenBudgets={openBudgetsSettings}
                  />
                </>
              )}
            </Show>
          ),
        }}
        notifications={{
          present: () => hasSharedNotices(noticeIndex()),
          children: notificationStack,
        }}
        proposal={proposalSlot}
        verify={{
          present: () => verify.suggesting(),
          children: () => (
            <VerifyTestNudge
              suggestion={verify}
              onOpenSettings={() =>
                props.onOpenTests()
              }
            />
          ),
        }}
        protection={{
          present: () =>
            sessionProtectionPresent(protection(), dismissedProtection()),
          children: () => (
            <SessionProtectionBanners
              protection={protection()}
              onDismiss={(id) =>
                setDismissedProtection((prev) => ({ ...prev, [id]: true }))
              }
            />
          ),
        }}
        promote={{
          present: showPromoteNudge,
          children: () => (
            <DraftPromoteBanner
              onPromote={() => {
                const id = props.shell.state.activeProjectId;
                if (id) openMoveDialog(id);
              }}
              onDismiss={() => {
                const projectId = props.shell.state.activeProjectId;
                if (projectId) dismissDraftPromoteBanner(projectId);
              }}
            />
          ),
        }}
        provider={{
          present: () => showNoProviderBanner() && !providerDismissed(),
          children: () => (
            <Show when={providerGap()} keyed>
              {(gap) => (
                <NoProviderCard
                  gap={gap}
                  onOpenProviders={openProvidersSettings}
                  onDismiss={() => setProviderDismissed(true)}
                />
              )}
            </Show>
          ),
        }}
        folder={{
          present: showNoFolderBanner,
          children: () => (
            <NoFolderBanner
              onAddFolder={() => void addFolderToActiveProject()}
              onDismiss={() => {
                const projectId = props.shell.state.activeProjectId;
                if (projectId) dismissNoFolderBanner(projectId);
              }}
            />
          ),
        }}
      />
    );
  };

  const ChatStageBody = (body: {
    chat: ActiveChat;
    surfaceActive: () => boolean;
  }) => (
    <>
      <ChatView
        needsProvider={showNoProviderBanner()}
        appStore={props.appStore}
        recents={props.recents}
        projects={props.projects}
        projectId={body.chat.projectId}
        projectDir={projectDirForChat()}
        sessionId={body.chat.sessionId}
        hasInitialPrompt={
          props.shell.state.foreground?.sessionId === body.chat.sessionId &&
          props.shell.state.foreground.initialPrompt === true
        }
        surfaceActive={body.surfaceActive()}
        servesSessionTabs={props.sessionPresented()}
        selectedWorkerId={selectedWorkerId()}
        onOpenWorker={openWorkers}
        onOpenFiles={props.onOpenFiles}
        onSend={sendPrompt}
        onStop={stopChat}
        visionSupport={coordinatorModelVisionSupport(
          props.settingsStore.state.providers,
          props.settingsStore.state.modelPolicy,
        )}
        providers={props.settingsStore.state.providers}
        providerKinds={props.settingsStore.state.providerKinds}
      />
    </>
  );

    const dock = chatTopDock(layer.chat);
    return (
    <ChatTabChromeProvider sessionKey={layer.chat.sessionId}>
        <div
          class={["den-shell-stage--chat den-shell-stage", {
            "den-stage-boot": layer.pending() === true,
            "den-stage-enter-fade": layer.pending() === true,
          }]}
          data-boot={layer.pending() ? "ready" : undefined}
        >
          <header
            class="den-shell-header-chat den-shell-header"
            {...nativeWindowEdgeAttributes(windowEdgeClaims("chat"))}
            {...chromeProps()}
            {...tauriDragRegionProps()}
          >
            <ChromeDragSurface />
            <ChatTabRail
              appStore={props.appStore}
              sessionId={layer.chat.sessionId}
              selectedWorkerId={selectedWorkerId()}
              onOpenWorker={openWorkers}
              worklogOpen={worklogOpen()}
              onOpenWorklog={openWorklog}
              navCollapsed={
                windowNavCollapsed() && (navTouchesChat() || splitLive())
              }
              navAutomaticallyCollapsed={navAutomaticallyCollapsed()}
              navSplitFallback={!navTouchesChat() && !contextHidden()}
              navSide={navSide()}
              onNavExpand={() => void showWindowNav()}
              conversationSeam={conversationSeam()}
              dock={dock}
              windowControlsStart={chatWindowControls("left")}
              windowControlsEnd={chatWindowControls("right")}
            />
          </header>
          <main class="den-shell-main" aria-label="Chat">
            <StageErrorBoundary stage="chat">
              <ChatStageBody
                chat={layer.chat}
                surfaceActive={layer.surfaceActive}
              />
            </StageErrorBoundary>
          </main>
        </div>
    </ChatTabChromeProvider>
    );
  }
