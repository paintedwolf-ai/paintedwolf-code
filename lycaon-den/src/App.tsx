import { startDocumentOutboxRelay } from "./files/documents/document-outbox-relay.ts";
import { documentResidency, windowDocumentBudget } from "./files/documents/document-residency.ts";
import { itemWindowViews } from "./platform/windows/item-windows.ts";
import { editorReplica, editorReplicaAt } from "./files/documents/editor-document.ts";
import { applyFilesBufferDocumentStatus } from "./files/documents/files-buffer-state.ts";
import { Show, createEffect, getOwner, runWithOwner, untrack } from "solid-js";
import { Shell } from "./components/shell/Shell.tsx";
import { createCriticalStop } from "./components/CriticalStopStage.tsx";
import { ConfirmDestructiveHost } from "./components/ConfirmDestructiveDialog.tsx";
import { HostFolderDialog } from "./components/HostFolderDialog.tsx";
import { TextEditContextMenuHost } from "./components/TextEditContextMenuHost.tsx";
import {
  bindAppConnection,
  captureConnectionGuard,
  connectAppBackend,
  disconnectAppBackend,
  getLycaonClient,
  onAttentionEvent,
  onAttentionResync,
  onProjectEvent,
  onSessionEvent,
} from "./platform/connection/app-connection.ts";
import { onProjectBackgroundEvent } from "./project/project-background-store.ts";
import { startAppBoot } from "./platform/connection/app-boot.ts";
import { rememberSessionChatFromStore } from "./chat/session/session-chat-cache.ts";
import { flushTranscriptRowHeightsToDisk } from "./chat/transcript/layout/transcript-row-heights-persist.ts";
import { createAppStore } from "./store/app-state.ts";
import { createWorktreeChoiceScope } from "./components/git/worktree-inventory.ts";
import { loadProjectRepos } from "./chat/actions/git-status-reads.ts";
import { createRecentsStore } from "./store/recents-store.ts";
import { createProjectsStore } from "./store/projects-store.ts";
import { createShellStore } from "./store/shell-store.ts";
import { createSettingsStore } from "./store/settings-store.ts";
import { createCostStore } from "./store/cost-store.ts";
import { createAttentionStore } from "./store/attention-store.ts";
import { createNoticeStore } from "./notices/notice-store.ts";
import { createEntityRetire } from "./lifecycle/entity-retire.ts";
import { createProjectSessionsStore } from "./store/project-sessions-store.ts";
import { mountNotificationService } from "./notifications/mount-notification-service.ts";
import { windowSubject } from "./platform/windows/window-subject.ts";
import { ChatDestinationPicker } from "./components/chatview/ChatDestinationPicker.tsx";
import { startComposerDocumentMirror } from "./chat/composer/composer-document-store.ts";
import { isTauriRuntime } from "./platform/runtime.ts";
import { nativeUpdateState } from "./settings/system/update-state.ts";
import { listenHostEvent } from "./platform/windows/window-channel.ts";
import { isIncludedProvider } from "./settings/providers/models-editor-model.ts";
import { WhatsNewNotice } from "./components/home/WhatsNewNotice.tsx";
import { mountUpdateNotice } from "./settings/system/mount-update-notice.ts";
import { mountStandingWatchNotices } from "./watches/mount-standing-watch-notices.ts";
import { EngineStartupStage } from "./components/EngineStartupStage.tsx";
import { engineStartupState } from "./platform/connection/engine-startup.ts";

const appStore = createAppStore();
// Notice scope survives foreground navigation.
const noticeStore = createNoticeStore();
const recentsStore = createRecentsStore();
const projectsStore = createProjectsStore(
  () => getLycaonClient(),
  { onProjectEvent },
  { captureClientGuard: captureConnectionGuard },
);
const attentionStore = createAttentionStore(() => getLycaonClient(), {
  onAttentionEvent,
});
onAttentionResync(() => void attentionStore.load());
const projectSessionsStore = createProjectSessionsStore(() => getLycaonClient(), {
  onSessionEvent,
  onProjectBackgroundEvent,
});
// A reopened stream refreshes events missed while disconnected.
onAttentionResync(() => void projectSessionsStore.refresh());
const shellStore = createShellStore("offline");
// One window-level worktree choice: inventories, pick reconciliation, and the picked ids requests carry.
createWorktreeChoiceScope({
  appStore,
  client: () => appStore.state.sidecarStatus === "connected" ? getLycaonClient() : null,
  activeProjectId: () => shellStore.state.activeProjectId,
  loadRepos: (client, projectId, chatId) => loadProjectRepos(appStore, client, projectId, chatId),
});
const settingsStore = createSettingsStore();
const costStore = createCostStore();
const entityRetire = createEntityRetire({
  notices: noticeStore,
  attention: attentionStore,
  recents: recentsStore,
});

function App() {
  const owner = getOwner();
  createEffect(
    () => windowDocumentBudget(1 + itemWindowViews().length),
    (budget) => { documentResidency.setBudget(budget); },
  );
  createEffect(() => undefined, () => {
    const connectionBinding = bindAppConnection({
      app: appStore, settings: settingsStore, costs: costStore, notices: noticeStore,
      retire: entityRetire, recents: recentsStore, shell: shellStore, projects: projectsStore,
    });
    const stopDocumentDelivery = startDocumentOutboxRelay(
      () => untrack(getLycaonClient),
      { replica: editorReplica, at: editorReplicaAt },
      document => applyFilesBufferDocumentStatus(document.project_id, document, true),
    );
    const stopComposerDocumentMirror = startComposerDocumentMirror();
    const subject = windowSubject();
    void startAppBoot({
      appStore,
      projects: projectsStore,
      recents: recentsStore,
      shell: shellStore,
      requestedSession: subject
        && subject.kind === "session"
        ? { projectId: subject.projectId, sessionId: subject.sessionId }
        : null,
      requestedProjectId:
        subject?.kind === "context" || subject?.kind === "file"
          ? subject.projectId
          : null,
      attachOnly: subject != null,
    }, connectionBinding.signal);
    // Only the main window delivers system notifications.
    const unmountNotifications = subject
      ? () => {}
      : runWithOwner(owner, () => mountNotificationService({
          attention: attentionStore,
          getClient: getLycaonClient,
        }));
    const unmountUpdates = subject || !isTauriRuntime()
      ? () => {}
      : runWithOwner(owner, () => mountUpdateNotice({ notices: noticeStore }));
    const unmountWatchNotices = runWithOwner(owner, () => mountStandingWatchNotices({
      notices: noticeStore,
      activeProjectId: () => shellStore.state.activeProjectId,
      getClient: () =>
        appStore.state.sidecarStatus === "connected" ? getLycaonClient() : null,
    }));
    let stopped = false;
    let stopUpdateRecovery = () => {};
    let updateRecoveryRetryTimer: ReturnType<typeof setTimeout> | undefined;
    const releaseUpdateRecovery = () => {
      if (updateRecoveryRetryTimer !== undefined) {
        clearTimeout(updateRecoveryRetryTimer);
        updateRecoveryRetryTimer = undefined;
      }
      stopUpdateRecovery();
      stopUpdateRecovery = () => {};
    };
    if (!subject && isTauriRuntime()) {
      const registerUpdateRecovery = (delayMs: number) => {
        if (stopped || connectionBinding.signal.aborted) return;
        void listenHostEvent("update-resume-engine", () => {
          if (stopped || connectionBinding.signal.aborted) return;
          disconnectAppBackend();
          void connectAppBackend(appStore).catch(() => undefined);
        }).then(
          (stop) => {
            if (stopped || connectionBinding.signal.aborted) stop();
            else stopUpdateRecovery = stop;
          },
          () => {
            if (stopped || connectionBinding.signal.aborted) return;
            updateRecoveryRetryTimer = setTimeout(() => {
              updateRecoveryRetryTimer = undefined;
              registerUpdateRecovery(Math.min(delayMs * 2, 30_000));
            }, delayMs);
          },
        );
      };
      registerUpdateRecovery(1_000);
    }
    const releaseBackground = () => {
      if (stopped) return;
      stopped = true;
      connectionBinding.signal.removeEventListener("abort", releaseBackground);
      releaseUpdateRecovery();
      stopDocumentDelivery();
      stopComposerDocumentMirror();
      unmountNotifications();
      unmountUpdates();
      unmountWatchNotices();
    };
    connectionBinding.signal.addEventListener("abort", releaseBackground, { once: true });
    return () => {
      connectionBinding.dispose();
      releaseBackground();
      rememberSessionChatFromStore(appStore);
      void flushTranscriptRowHeightsToDisk().catch(() => undefined);
    };
  });

  const criticalStop = createCriticalStop(appStore);

  return (
    <>
      {/* Context actions remain available during startup and recovery. */}
      <Show
        when={engineStartupState().status === "idle" && !nativeUpdateState.state()?.startup_pending}
        fallback={<EngineStartupStage />}
      >
        <Show when={!criticalStop.spec()} fallback={criticalStop.view()}>
          <Show when={!windowSubject()}><WhatsNewNotice notices={noticeStore} localRuntime={settingsStore.state.providers.find(isIncludedProvider)?.local_runtime} /></Show>
          <Shell
            shell={shellStore}
            recents={recentsStore}
            projects={projectsStore}
            attention={attentionStore}
            projectSessions={projectSessionsStore}
            appStore={appStore}
            notices={noticeStore}
            settingsStore={settingsStore}
            costStore={costStore}
          />
          <ChatDestinationPicker
            projectSessions={projectSessionsStore}
            recents={recentsStore}
          />
        </Show>
      </Show>
      <ConfirmDestructiveHost />
      <HostFolderDialog />
      <TextEditContextMenuHost />
    </>
  );
}

export default App;
