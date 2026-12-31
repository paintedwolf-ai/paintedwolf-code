import { createChatGitBinding } from "./chat-git-binding.ts";
import { Show, createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import { isBackendReachable } from "../../platform/connection/sidecar-status.ts";
import { createTranscriptViewportController, registerTranscriptViewport, TranscriptViewportProvider } from "../../chat/stream/transcript-viewport.tsx";
import { getLycaonClient, noticeReporterFor } from "../../platform/connection/app-connection.ts";
import { sessionScope } from "../../notices/notice-scope.ts";
import { NoticeReporterProvider } from "../../notices/notice-reporter.tsx";
import { ensureSessionChrome } from "../../chat/session/session-chrome.ts";
import { BlueprintReviewModal } from "../blueprint/BlueprintReviewModal.tsx";
import { DenButton } from "../primitives/DenButton.tsx";
import { useChatTabChrome } from "../../chat/composer/chat-tab-chrome.tsx";
import { isPendingSessionId } from "../../chat/session/session-scope.ts";
import { setChatTabRailBindings } from "../../chat/composer/chat-tab-rail-bindings.ts";
import { createChatBlueprintState } from "../blueprint/chat-blueprint-state.ts";
import { createChatTabsState } from "./chat-tabs.ts";
import { createChatWorkflowState } from "./chat-workflow-state.ts";
import { createQueueController } from "./queue-controller.ts";
import { SessionRecoverDialog } from "../transcript/SessionRecoverDialog.tsx";
import { announce } from "../../platform/interaction/announcer.tsx";
import { createInvocationLiveToolRecording } from "../../chat/visual/invocation-live-tool-recording.ts";
import type { ChatViewProps } from "./chat-view-props.ts";
import { createChatViewActivity } from "./chat-view-activity.ts";
import { createChatViewRecovery } from "./chat-view-recovery.ts";
import { createChatViewAttachments } from "./chat-view-attachments.ts";
import { createChatViewComposer } from "./chat-view-composer.tsx";
import { ChatViewTranscript } from "./chat-view-transcript.tsx";
import { createChatViewTranscript } from "./chat-view-transcript-runtime.ts";


export function ChatView(props: ChatViewProps) {
  const chrome = useChatTabChrome();
  const viewport = createTranscriptViewportController({
    projectId: () => props.projectId,
    sessionId: () => props.sessionId,
  });

  createEffect(() => props.sessionId, () => untrack(() => registerTranscriptViewport(viewport), false));

  const chatNotices = () =>
    noticeReporterFor(sessionScope(props.projectId, props.sessionId));

  const activity = createChatViewActivity(props);
  const { offline, chatLive, catalogRun, currentProject } = activity;

  const tabs = createChatTabsState({
    chrome,
    appStore: props.appStore,
    projects: untrack(() => props.projects.state.projects, false),
    sessionId: () => props.sessionId,
    projectDir: () => props.projectDir,
    offline,
  });

  createInvocationLiveToolRecording({
    sessionId: () => props.sessionId?.trim() ?? "",
    getClient: () => getLycaonClient(),
    isActive: () =>
      Boolean(props.sessionId?.trim()) &&
      !isPendingSessionId(props.sessionId?.trim() ?? ""),
  });

  createEffect(() => {
    const sessionId = props.sessionId;
    if (!sessionId || isPendingSessionId(sessionId)) return;
    // Connection changes retry session chrome hydration.
    if (!isBackendReachable(props.appStore.state.sidecarStatus)) return;
    const client = getLycaonClient();
    return client ? { client, sessionId, store: props.appStore } : undefined;
  }, request => {
    if (!request) return;
    untrack(() => {
      void ensureSessionChrome(request.store, request.client, request.sessionId).catch(() => undefined);
    }, false);
  });

  const clientOrThrow = () => {
    const client = getLycaonClient();
    if (!client) throw new Error("The app is still starting. Try again in a moment.");
    return client;
  };

  /** Status supplies the reactive connection edge. */
  const connectedClient = () =>
    props.appStore.state.sidecarStatus === "connected"
      ? getLycaonClient()
      : null;

  const [chatRootEl, setChatRootEl] = createSignal<HTMLElement | undefined>(undefined, { ownedWrite: true });
  const surfaceActive = () => props.surfaceActive !== false;
  const transcript = createChatViewTranscript(props, viewport, chrome, activity, surfaceActive, () => composer.resetAsk());
  const { scrollToRun } = transcript;

  const [composerRefocus, setComposerRefocus] = createSignal(0);
  const { dragActive, dropBlockedReason } = createChatViewAttachments(props, chatRootEl, catalogRun, surfaceActive, chatNotices);
  const [composerRehydrate, setComposerRehydrate] = createSignal(0);
  const workflow = createChatWorkflowState({
    appStore: props.appStore,
    projects: untrack(() => props.projects.state.projects, false),
    sessionId: () => props.sessionId,
    projectDir: () => props.projectDir,
    catalogRun,
    workflowsOpen: tabs.workflowsOpen,
    setWorkflowsOpen: tabs.setWorkflowsOpen,
    scrollToRun,
    clientOrThrow,
    onArmed: () => setComposerRefocus((n) => n + 1),
  });

  const blueprint = createChatBlueprintState({
    appStore: props.appStore,
    projects: untrack(() => props.projects.state.projects, false),
    sessionId: () => props.sessionId,
    projectDir: () => props.projectDir,
    catalogRun,
    catalog: () => props.appStore.state.workflowCatalog,
    workflowsOpen: tabs.workflowsOpen,
    setWorkflowsOpen: tabs.setWorkflowsOpen,
    withWorkflow: workflow.withWorkflow,
    clientOrThrow,
    onOpenFiles: props.onOpenFiles,
    exitWorkflow: (reason) => workflow.bindExit(reason),
  });

  const queue = createQueueController({
    appStore: props.appStore,
    sessionId: () => props.sessionId,
    // Both queue send actions resume following.
    onSend: () => {
      viewport.jumpToTail(true);
    },
  });

  const composer = createChatViewComposer(props, { activity, viewport, chrome, workflow, blueprint, queue, surfaceActive, composerRefocus, composerRehydrate, clientOrThrow, connectedClient, chatNotices });
  const { sendWithStreamFollow, sendPromptWithStreamFollow, hasPromptOwner } = composer;

  const recoveryState = createChatViewRecovery(props, { chatLive, sendWithStreamFollow, sendPromptWithStreamFollow, hasPromptOwner, setComposerRehydrate, setComposerRefocus });
  const { recoverTarget, recoverBusy, recoverPreview, recoverPreviewLoading, setRecoverPreviewRevision, canReplayRecovery, expiredRecovery, committedContinueOnly, replacesUnsentComposer, confirmWillSend, hasUnfinishedRewind, canDiscardRecovery, bannerKind, showUnfinishedBanner, recoverError, committedRecovery, confirmRecovery, cancelRecovery, discardRecovery, reopenRecovery } = recoveryState;
  createEffect(bannerKind, (kind) => {
    if (kind === "unfinished") announce("A rewind in this chat is unfinished.");
    else if (kind === "expired") announce("A previous rewind may have been done; the message text cannot be brought back.");
  });

  const gitBinding = createChatGitBinding({
    appStore: () => props.appStore,
    projects: () => props.projects,
    projectDir: () => props.projectDir,
    projectId: () => props.projectId,
    sessionId: () => props.sessionId,
    clientOrThrow, chatNotices, sendWithStreamFollow,
  });

  // The stream controls terminal worker state.
  const [cancellationRevision, bumpCancellationRevision] = createSignal(0);
  let workerCancellation: string | null = null;
  const cancellingWorkerId = () => { cancellationRevision(); return workerCancellation; };

  const cancelWorker = (workerId: string) => {
    const client = getLycaonClient();
    if (!client || workerCancellation) return;
    workerCancellation = workerId;
    bumpCancellationRevision(revision => revision + 1);
    void client.cancelWorker(workerId)
      .catch(err => chatNotices().reportError(err))
      .finally(() => {
        workerCancellation = null;
        bumpCancellationRevision(revision => revision + 1);
      });
  };

  // Bindings belong to the resident layer that serves the session's tabs.
  const railBindingsClaim = {};
  // One answer per change, so a showing chat does not re-claim over its successor.
  const servesTabs = createMemo(() => surfaceActive() || props.servesSessionTabs === true);

  createEffect(() => servesTabs() ? { sessionId: props.sessionId, git: gitBinding() } : undefined, binding => {
    if (!binding) {
      setChatTabRailBindings(null, railBindingsClaim);
      return;
    }
    setChatTabRailBindings(
      {
        sessionId: binding.sessionId,
        workflows: {
          workflowPickerOpen: workflow.pickerOpen,
          workflowError: workflow.error,
          workflowBusy: workflow.busy,
          onExit: (run) => workflow.bindExit(undefined, run),
          onPause: () => workflow.bindPause(),
          onResume: () => workflow.bindResume(),
          onAdvance: () => workflow.bindAdvance(),
          onReviewInChat: () => blueprint.scrollToBlueprintCard(),
          onOpenPicker: () => workflow.openPicker(),
          onClosePicker: () => workflow.closePicker(),
          onArmWorkflow: (wf) => workflow.armWorkflow(wf),
          onJumpToRun: (run) => workflow.bindJumpToRun(run),
        },
        git: binding.git,
        onCancelWorker: cancelWorker,
        cancellingWorkerId,
      },
      railBindingsClaim,
    );
  });
  onCleanup(() => setChatTabRailBindings(null, railBindingsClaim));

  return (
    // Nested surfaces report against this chat.
    <NoticeReporterProvider reporter={chatNotices()}>
    <TranscriptViewportProvider value={viewport}>
      <section
        class="den-chat"
        aria-label="Chat"
        data-testid="chat-view"
        ref={setChatRootEl}
      >
        <Show when={dragActive()}>
          <div
            class="den-chat-drop-overlay"
            data-testid="chat-drop-overlay"
            aria-hidden="true"
          >
            <p class="den-chat-drop-overlay__affordance">
              {dropBlockedReason() ??
                "Drop to add to chat"}
            </p>
          </div>
        </Show>
        <div class="den-chat-conversation">
          <ChatViewTranscript chat={props} activity={activity} viewport={viewport}
            runtime={transcript} workflow={workflow} blueprint={blueprint}
            recoveryState={recoveryState} sendWithStreamFollow={sendWithStreamFollow}
            connectedClient={connectedClient} chatNotices={chatNotices} surfaceActive={surfaceActive} />
          <Show when={showUnfinishedBanner()}>
            <div
              class="den-chat-unfinished-rewind"
              role="region"
              aria-label={
                bannerKind() === "running"
                  ? "Rewind in progress"
                  : bannerKind() === "reloading"
                    ? "Reloading chat"
                    : "Unfinished rewind"
              }
              data-testid="chat-unfinished-rewind-banner"
            >
              <span>
                {bannerKind() === "running"
                  ? "Rewinding this chat…"
                  : bannerKind() === "reloading"
                    ? "Reloading this chat…"
                    : bannerKind() === "expired"
                      ? "A previous rewind may have been done; the message text cannot be brought back."
                      : "A rewind in this chat is unfinished."}
              </span>
              <DenButton
                variant="link"
                data-testid="chat-reopen-unfinished-rewind"
                onClick={reopenRecovery}
              >
                Open rewind
              </DenButton>
            </div>
          </Show>
          {composer.render()}
        </div>

        <SessionRecoverDialog
          target={recoverTarget()}
          busy={recoverBusy()}
          stopsLive={chatLive()}
          committed={Boolean(committedRecovery())}
          expired={expiredRecovery()}
          continueOnly={committedContinueOnly()}
          canReplay={canReplayRecovery()}
          replacesUnsentComposer={replacesUnsentComposer()}
          confirmWillSend={confirmWillSend()}
          canClose={hasUnfinishedRewind()}
          canDiscard={canDiscardRecovery()}
          preview={recoverPreview()}
          roots={currentProject()?.roots}
          previewLoading={recoverPreviewLoading()}
          onRefresh={() => setRecoverPreviewRevision((n) => n + 1)}
          error={recoverError()}
          onConfirm={() => void confirmRecovery()}
          onCancel={cancelRecovery}
          onDiscard={discardRecovery}
        />

        <BlueprintReviewModal
          reviewOpen={blueprint.reviewOpen()}
          initialView={blueprint.reviewView()}
          selectedBlueprintPath={blueprint.selectedBlueprintPath()}
          blueprintName={blueprint.name()}
          error={blueprint.error()}
          warning={blueprint.warning()}
          serverContent={blueprint.reviewServerContent()}
          displayContent={blueprint.reviewDisplayContent()}
          tasks={blueprint.reviewTasks()}
          tasksError={blueprint.reviewTasksError()}
          tasksMissing={blueprint.reviewTasksMissing()}
          tasksLoading={blueprint.reviewTasksLoading()}
          tasksStale={blueprint.reviewTasksStale()}
          tasksStaleMessage={blueprint.reviewTasksStaleMessage()}
          projectId={props.projectId}
          appStore={props.appStore}
          roots={currentProject()?.roots ?? []}
          awaitingApproval={blueprint.awaitingApproval()}
          canApprove={blueprint.reviewCanApprove()}
          changed={blueprint.blueprintChangedWarning()}
          choiceTransitions={blueprint.choiceTransitions()}
          onClose={() => blueprint.closeReview()}
          onOpenInFiles={() => blueprint.openInFiles()}
          onDocumentSessionChange={blueprint.setDocumentSession}
          onApprove={() => blueprint.approve()}
          onChoiceTransition={(id) => blueprint.fireChoiceTransition(id)}
          onRequestChanges={async (text) => {
            const reviewToken = blueprint.reviewInstance();
            const requestSessionId = props.sessionId;
            if (!(await blueprint.savePendingEdits())) return false;
            if (props.sessionId !== requestSessionId || blueprint.reviewInstance() !== reviewToken) {
              return false;
            }
            const blueprintPath = blueprint.activeBlueprintPath();
            if (blueprintPath) blueprint.bindBlueprintPath(blueprintPath);
            const accepted = await sendWithStreamFollow({ text });
            if (accepted === false) return false;
            if (props.sessionId === requestSessionId) {
              blueprint.closeReview(reviewToken);
            }
            return true;
          }}
        />
      </section>
    </TranscriptViewportProvider>
    </NoticeReporterProvider>
  );
}
