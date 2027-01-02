import { composingStepLabel } from "../../chat/transcript/projection/generating-tokens.ts";
import { Show, createEffect, createMemo, createSignal, untrack } from "solid-js";
import { composerAttachFocusPulse } from "../../chat/composer/add-to-chat.ts";
import { isChatActivityLive } from "../../chat/session/session-activity.ts";
import { pendingCheckpointsForSession } from "../../chat/actions/chat-actions.ts";
import { resolveContentApply, resolveToolApproval } from "../../chat/checkpoint/checkpoint-actions.ts";
import { checkpointKindKnown } from "../../chat/checkpoint/checkpoint-model.ts";
import { dockVisibleCheckpointId, lastFocusedCheckpointId, pickRedirectTarget } from "../../chat/checkpoint/redirect-target.ts";
import { getLycaonClient, type noticeReporterFor } from "../../platform/connection/app-connection.ts";
import { reopenUnfinishedRewindIfActive } from "../../chat/recovery/session-recovery.ts";
import { QueuePopover } from "./QueuePopover.tsx";
import { Composer } from "./Composer.tsx";
import { createChatViewMode } from "./chat-view-mode.tsx";
import { ComposerChromeStack } from "./ComposerChromeStack.tsx";
import { APPROVALS_COPY } from "../../settings/security/approvals-copy.ts";
import { SessionWorkflowLauncher } from "./SessionWorkflowLauncher.tsx";
import {
  ASK_INPUT_HINT,
  NEW_CHAT_AGENT_INPUT_HINT,
  WORKFLOW_NEEDS_AGENT,
  WORKFLOW_NEEDS_AGENT_HINT,
  WORKFLOW_NEEDS_AGENT_NOTICE,
} from "./session-mode-copy.ts";
import { CheckpointCards } from "../checkpoint/CheckpointCards.tsx";
import { AskUserDock } from "../workflow/AskUserDock.tsx";
import type { AskUserDockSubmitFn } from "../workflow/AskUserDock.tsx";
import { askUserDockMeta, pendingAskFeedbackEntry, pendingWorkflowFeedback, retainAskDockMeta, workflowFeedbackComposerPlaceholder } from "../../workflow/workflow-feedback-model.ts";
import { isAmbientRootRun } from "../../workflow/workflow-run-stack.ts";
import { clearUnreadBoundary } from "../../attention/unread-boundary.ts";
import { armedComposerPlaceholder, armedWorkflowFromPickerRow, resolveComposerWorkflowStart } from "../../chat/workflow/workflow-arm.ts";
import { clearPendingArmWorkflow, peekArmWorkflow } from "../../chat/workflow/pending-arm.ts";
import { closeFind } from "../../find/find-controller.ts";
import type { Accessor } from "solid-js";
import type { ChatViewProps } from "./chat-view-props.ts";
import type { createChatViewActivity } from "./chat-view-activity.ts";
import type { createChatWorkflowState } from "./chat-workflow-state.ts";
import type { createChatBlueprintState } from "../blueprint/chat-blueprint-state.ts";
import type { createQueueController } from "./queue-controller.ts";
import type { createTranscriptViewportController } from "../../chat/stream/transcript-viewport.tsx";
import type { ChatTabChromeValue } from "../../chat/composer/chat-tab-chrome.tsx";
import { CHECKPOINT_KIND } from "../../api/vocab.generated.ts";

type ComposerOptions = {
  activity: ReturnType<typeof createChatViewActivity>;
  viewport: ReturnType<typeof createTranscriptViewportController>;
  chrome: ChatTabChromeValue;
  workflow: ReturnType<typeof createChatWorkflowState>;
  blueprint: ReturnType<typeof createChatBlueprintState>;
  queue: ReturnType<typeof createQueueController>;
  surfaceActive: Accessor<boolean>;
  composerRefocus: Accessor<number>;
  composerRehydrate: Accessor<number>;
  clientOrThrow: () => NonNullable<ReturnType<typeof getLycaonClient>>;
  connectedClient: () => ReturnType<typeof getLycaonClient>;
  chatNotices: () => ReturnType<typeof noticeReporterFor>;
};

export function createChatViewComposer(props: ChatViewProps, options: ComposerOptions) {
  const { viewport, chrome, workflow, blueprint, queue, surfaceActive, composerRefocus, composerRehydrate, clientOrThrow, connectedClient, chatNotices } = options;
  const { activeRun, catalogRun, chatLive, stopping, thinkingLabel, effectiveTurnClock, pauseHint, launcherTiles, showSessionLauncher, sessionHoldsExternalContent } = options.activity;
  const [askRefocusPulse, setAskRefocusPulse] = createSignal(0);
  const mode = createChatViewMode(props.appStore, () => props.sessionId, surfaceActive, connectedClient, () => chatNotices().reportError);
  const armedNeedsAgent = () => mode.view().workflowNeedsAgent && workflow.armed()?.requiresAgent;
  const composerRequest = () => {
    const run = activeRun();
    const ui = run?.ui;
    if (mode.view().workflowNeedsAgent && isAmbientRootRun(run) &&
        ui?.request?.cadence === "each_turn") {
      return undefined;
    }
    return ui;
  };
  const [checkpointRefocusPulse, setCheckpointRefocusPulse] = createSignal(0);
  let askDockSubmit: AskUserDockSubmitFn | undefined;
  let followAnsweredAsk: (() => void) | undefined;
  const [askAnswerReady, setAskAnswerReady] = createSignal(false);
  const [askChoiceEnterTarget, setAskChoiceEnterTarget] = createSignal<
    ((target: EventTarget | null) => boolean) | null
  >(null);
  /** Keeps minimized state across keyed dock mounts. */
  const [askMinimized, setAskMinimized] = createSignal(false);
  /** Outlives AskUserDock when a refresh closes a question answered elsewhere. */
  const [askNotice, setAskNotice] = createSignal<string | null>(null);

  const composingLabel = createMemo(() => composingStepLabel(props.appStore.state.messages));

  const pendingAsk = createMemo(() => pendingWorkflowFeedback(activeRun()));
  const pendingAskEntry = createMemo(() =>
    pendingAskFeedbackEntry(
      props.appStore.state.messages,
      pendingAsk()?.phase_id,
      activeRun()?.id,
    ),
  );
  const pendingAskRun = createMemo(() => {
    const run = activeRun();
    if (!run) return undefined;
    const fromHistory = props.appStore.state.workflowRuns.find((candidate) => candidate.id === run.id);
    if (fromHistory) {
      return run.revision >= fromHistory.revision ? run : fromHistory;
    }
    return run;
  });
  const pendingAskMeta = createMemo(() => {
    const pending = pendingAsk();
    if (!pending) return undefined;
    return askUserDockMeta(pending, pendingAskEntry()?.meta);
  });
  // A queued send waits while its tool approval is parked.
  const sendWaitingOnApproval = createMemo(
    () =>
      (props.appStore.state.queueDraft?.sending ?? false) &&
      pendingCheckpointsForSession(props.appStore, props.sessionId).some(
        (cp) => cp.kind === CHECKPOINT_KIND.TOOL_APPROVAL,
      ),
  );

  const approvalRedirectCheckpoint = createMemo(() =>
    pickRedirectTarget(
      pendingCheckpointsForSession(props.appStore, props.sessionId),
      lastFocusedCheckpointId(),
      dockVisibleCheckpointId(),
    ),
  );
  /** Phase identity preserves dock-local answers. */
  const checkpointConnection = createMemo(() => {
    const client = connectedClient();
    return client ? { client } : undefined;
  }, { equals: (previous, next) => previous?.client === next?.client });

  const askDockKey = createMemo(() => {
    const phaseId = (pendingAsk()?.phase_id ?? "").trim();
    if (!phaseId || !props.sessionId || !getLycaonClient()) return null;
    const runId = (activeRun()?.id ?? "").trim();
    return `${runId}:${phaseId}`;
  });
  const retainedPendingAsk = createMemo<
    ReturnType<typeof retainAskDockMeta>
  >((previous) =>
    retainAskDockMeta(
      previous,
      pendingAskMeta(),
      askDockKey() ? (pendingAsk()?.phase_id ?? "").trim() : null,
      activeRun()?.id ?? null,
    ),
  );
  const retainedPendingAskMeta = () => retainedPendingAsk()?.meta;
  createEffect(
    () => Boolean(retainedPendingAskMeta()),
    (mounted) => {
      if (!mounted) setAskAnswerReady(false);
    },
  );

  createEffect(
    () => props.sessionId,
    () => {
      setAskNotice(null);
    },
  );

  createEffect(
    () => pendingAsk()?.phase_id,
    (phase, prev) => untrack(() => {
        if (!phase || phase === prev) return;
        // The ask controls composer focus.
        closeFind();
        setAskNotice(null);
        setAskRefocusPulse((n) => n + 1);
        setAskMinimized(false);
    }, false),
  );

  createEffect(() => {
    const pending = peekArmWorkflow(props.sessionId);
    if (!pending) return;
    const next = armedWorkflowFromPickerRow(pending);
    return next ? { next, current: workflow.armed() } : undefined;
  }, requested => {
    if (!requested) return;
    const { current, next } = requested;
    if (
      current &&
      current.workflow_id === next.workflow_id &&
      (current.preset_id ?? "") === (next.preset_id ?? "")
    ) {
      return;
    }
    workflow.setArmed(next);
  });

  const isUnconsumedSend = (result: import("./Composer.tsx").ComposerSendResult): boolean =>
    result === false ||
    (typeof result === "object" && result !== null && result.consumed === "none");

  const sendPromptWithStreamFollow = async (
    payload: import("./Composer.tsx").ComposerSendPayload,
  ): Promise<boolean | void> => {
    const result: import("./Composer.tsx").ComposerSendResult = await props.onSend({
      ...payload,
      onPendingSend: (destination) => {
        payload.onPendingSend?.(destination);
        if (destination === "transcript") {
          clearUnreadBoundary(props.sessionId);
          viewport.jumpToTail(false);
        }
      },
    });
    if (isUnconsumedSend(result)) return false;
    return true;
  };

  const sendBlocked = () => Boolean(armedNeedsAgent()) && !pendingAsk() && !approvalRedirectCheckpoint();
  const handleComposerSend = async (
    payload: import("./Composer.tsx").ComposerSendPayload,
  ): Promise<import("./Composer.tsx").ComposerSendResult> => {
    if (reopenUnfinishedRewindIfActive(props.sessionId)) return { consumed: "none" };
    setAskNotice(null);
    if (payload.recovery || payload.recoveryContinuationId) return sendPromptWithStreamFollow(payload);
    const hasUnsupportedAttachments = Boolean(
      (payload.attachments?.length ?? 0) > 0 || (payload.references?.length ?? 0) > 0,
    );
    const pending = pendingAsk();
    if (pending) {
      // The draft survives while the question dock mounts.
      if (!askDockSubmit) return { consumed: "none" };
      const result = await askDockSubmit(
        payload.text ?? "",
        payload.secrets,
        hasUnsupportedAttachments,
      );
      if (!result) return { consumed: "none" };
      if (result === "keep-draft") return { consumed: "none" };
      return { consumed: "text-only", clearSecrets: Boolean(payload.secrets?.length) };
    }

    // Composer direction rejects the active approval without consuming staged non-secret attachments.
    const approval = approvalRedirectCheckpoint();
    if (approval) {
      const direction = payload.text?.trim() ?? "";
      if (!direction && !payload.secrets?.length) return { consumed: "none" };
      const client = getLycaonClient();
      if (!client) return { consumed: "none" };
      if (!checkpointKindKnown(approval.kind)) return { consumed: "none" };
      const denyWithDirection = (): Promise<void> => {
        switch (approval.kind) {
          case CHECKPOINT_KIND.CONTENT_APPLY:
            return resolveContentApply(client, approval, "reject", {
              guidance: direction,
              secrets: payload.secrets,
            });
          case CHECKPOINT_KIND.TOOL_APPROVAL:
            return resolveToolApproval(client, approval, "reject", {
              guidance: direction,
              secrets: payload.secrets,
            });
        }
      };
      const followLatest = viewport.followWhenSettled();
      try {
        await denyWithDirection();
        followLatest();
        return { consumed: "text-only", clearSecrets: Boolean(payload.secrets?.length) };
      } catch (err) {
        chatNotices().reportError(err);
        return { consumed: "none" };
      }
    }

    if (armedNeedsAgent()) return { consumed: "none" };

    const text = payload.text?.trim() ?? "";
    const armed = workflow.armed();

    const resolution = resolveComposerWorkflowStart({
      text,
      catalog: props.appStore.state.workflowCatalog,
      armed,
      askMode: mode.view().workflowNeedsAgent,
    });
    if (resolution.kind === "needs_agent") {
      chatNotices().reportError(new Error(WORKFLOW_NEEDS_AGENT_NOTICE));
      return { consumed: "none" };
    }
    if (resolution.kind === "arm") {
      workflow.setArmed(resolution.armed);
      return { consumed: "text-only" };
    }
    workflow.clearArmed();
    clearPendingArmWorkflow();
    return sendPromptWithStreamFollow({ ...payload, text: resolution.text });
  };

  const sendWithStreamFollow = async (
    payload: import("./Composer.tsx").ComposerSendPayload,
  ): Promise<boolean | void> => {
    const result = await handleComposerSend(payload);
    if (isUnconsumedSend(result)) return false;
    return true;
  };

  const hasPromptOwner = () =>
    Boolean(
      pendingAsk() ||
      approvalRedirectCheckpoint() ||
      armedNeedsAgent() ||
      workflow.armed(),
    );

  return { sendWithStreamFollow, sendPromptWithStreamFollow, hasPromptOwner, resetAsk: () => setAskMinimized(false), render: () => (
          <ComposerChromeStack
            active={surfaceActive()}
            dockRef={() => {}}
            queue={
              <QueuePopover
                items={props.appStore.state.queueDraft?.queue_items ?? []}
                pendingSends={props.appStore.state.pendingSends[props.sessionId] ?? []}
                running={isChatActivityLive(
                  props.appStore,
                  props.sessionId,
                )}
                paused={props.appStore.state.queueDraft?.hold ?? false}
                sending={props.appStore.state.queueDraft?.sending ?? false}
                arranging={queue.arranging()}
                unsavedText={(id) => queue.unsavedText(id)}
                onDraftText={(id, text, savedText) => queue.setDraftText(id, text, savedText)}
                onDiscardDraft={(id) => queue.discardDraft(id)}
                onBeginArrange={() => queue.beginArrange()}
                onEndArrange={() => queue.endArrange()}
                onSetPaused={(paused) => queue.setPaused(paused)}
                onFireNow={(id) => queue.fireNow(id)}
                onRemove={(id) => queue.remove(id)}
                onUpdate={(id, text) => queue.update(id, text)}
                onReorder={(ids) => queue.reorder(ids)}
                onLink={(ids) => queue.link(ids)}
                onUnlink={(ids) => queue.unlink(ids)}
                onSend={() => queue.send()}
                onCancelSend={() => queue.cancelSend()}
                sendWaitingOnApproval={sendWaitingOnApproval()}
              />
            }
            launcher={{
              present: showSessionLauncher,
              children: () => (
                <SessionWorkflowLauncher
                  tiles={launcherTiles()}
                  busy={workflow.busy()}
                  askMode={mode.view().workflowNeedsAgent}
                  armedWorkflowId={workflow.armed()?.workflow_id}
                  heading={(() => {
                    const armed = workflow.armed();
                    return armed
                      ? `${armed.label} selected — ${armedNeedsAgent() ? WORKFLOW_NEEDS_AGENT : "send a message to start"}`
                      : undefined;
                  })()}
                  onSelect={(wf) => workflow.armWorkflow(wf)}
                  onBrowseAll={() => workflow.toggleDrawerWithPicker()}
                />
              ),
            }}
            arm={{
              present: () => workflow.armed() != null,
              children: () => (
                <Show when={workflow.armed()} keyed>
                  {(armed) => (
                    <div
                      class="den-workflow-arm-chip"
                      data-testid="workflow-arm-chip"
                      role="status"
                    >
                      <span class="den-workflow-arm-chip__label">
                        {armed.label} — <Show when={armedNeedsAgent()} fallback="send to start">
                          {WORKFLOW_NEEDS_AGENT}
                        </Show>
                      </span>
                      <button
                        type="button"
                        class="den-workflow-arm-chip__clear"
                        aria-label={`Clear ${armed.label}`}
                        data-testid="workflow-arm-chip-clear"
                        onClick={() => workflow.clearArmed()}
                      >
                        ×
                      </button>
                    </div>
                  )}
                </Show>
              ),
            }}
            checkpoint={{
              // The slot survives transient reconnects.
              present: () =>
                Boolean(
                  props.sessionId &&
                    pendingCheckpointsForSession(props.appStore, props.sessionId)
                      .length,
                ),
              children: () => (
                <Show when={checkpointConnection()} keyed>
                  {({ client }) => (
                    <CheckpointCards
                      appStore={props.appStore}
                      projects={props.projects}
                      client={client}
                      sessionId={props.sessionId}
                      projectDir={props.projectDir}
                      onFocusReturn={() => setCheckpointRefocusPulse((n) => n + 1)}
                    />
                  )}
                </Show>
              ),
            }}
            ask={{
              present: () => Boolean(pendingAsk() && props.sessionId),
              children: () => (
                // Run or phase changes reset local answer state.
                <Show when={askDockKey()} keyed>
                  {(dockKey) => (
                    <Show when={retainedPendingAskMeta()} keyed>
                      {(dockMeta) => {
                        let ownedSubmit: AskUserDockSubmitFn | undefined;
                        const askedInSession = untrack(() => props.sessionId);
                        return (
                          <AskUserDock
                            meta={dockMeta}
                            client={clientOrThrow()}
                            sessionId={props.sessionId}
                            runId={pendingAskRun()?.id ?? ""}
                            runRevision={pendingAskRun()?.revision ?? 0}
                            entryKey={pendingAskEntry()?.entryKey}
                            appStore={props.appStore}
                            registerSubmit={(fn) => {
                              if (fn) {
                                ownedSubmit = fn;
                                askDockSubmit = fn;
                              } else if (askDockSubmit === ownedSubmit) {
                                askDockSubmit = undefined;
                              }
                            }}
                            onSubmitStart={() => {
                              followAnsweredAsk = viewport.followWhenSettled();
                            }}
                            onResolved={() => {
                              setAskNotice(null);
                              followAnsweredAsk?.();
                            }}
                            onAnsweredElsewhere={(message) => {
                              // The answer may arrive after another question or chat took this place.
                              const shown = untrack(askDockKey);
                              if (props.sessionId !== askedInSession || (shown && shown !== dockKey)) return;
                              setAskNotice(message);
                            }}
                            onAnswerReadyChange={setAskAnswerReady}
                            onChoiceEnterTargetChange={(fn) =>
                              setAskChoiceEnterTarget(() => fn)
                            }
                            minimized={askMinimized()}
                            onMinimizedChange={setAskMinimized}
                          />
                        );
                      }}
                    </Show>
                  )}
                </Show>
              ),
            }}
            composer={
              <>
                <Show when={askNotice()}>
                  {(msg) => (
                    <p
                      class="den-ask-user-dock-error"
                      data-testid="composer-ask-notice"
                      role="status"
                    >
                      {msg()}
                    </p>
                  )}
                </Show>
                <Composer
                modeControl={mode.control}
                approvalsRevision={props.appStore.state.approvalsRevision}
                sidecarStatus={props.appStore.state.sidecarStatus}
                sessionId={props.sessionId}
                projectId={props.projectId}
                claimFocus={surfaceActive()}
                chatHydrationLock={props.appStore.state.chatHydrationLock}
                sessionStatus={props.appStore.state.currentSession?.status}
                focusWhen={props.sessionId}
                refocusPulse={
                  chrome.tabRefocus() +
                  composerRefocus() +
                  askRefocusPulse() +
                  checkpointRefocusPulse() +
                  composerAttachFocusPulse()
                }
                rehydrateDraftPulse={composerRehydrate()}
                needsProvider={props.needsProvider}
                activeWorkflow={catalogRun()}
                workflowCatalog={props.appStore.state.workflowCatalog}
                pauseHint={pauseHint()}
                visionSupport={props.visionSupport}
                placeholder={(() => {
                  const armed = workflow.armed();
                  const modeView = mode.view();
                  return (
                    (approvalRedirectCheckpoint()
                      ? APPROVALS_COPY.card.composerRedirect.placeholder
                      : null) ??
                    (armed ? (armedNeedsAgent() ? WORKFLOW_NEEDS_AGENT_HINT : armedComposerPlaceholder(armed)) : null) ??
                    blueprint.composerPlaceholder() ??
                    workflowFeedbackComposerPlaceholder(
                      activeRun(),
                      pendingAskMeta(),
                    ) ??
                    composerRequest()?.request?.question ??
                    (modeView.workflowNeedsAgent ? ASK_INPUT_HINT : undefined) ??
                    (modeView.show && !modeView.started ? NEW_CHAT_AGENT_INPUT_HINT : undefined)
                  );
                })()}
                emptySubmitEnabled={
                  Boolean(workflow.armed() && !armedNeedsAgent()) ||
                  composerRequest()?.request?.cadence === "each_turn" ||
                  composerRequest()?.request_state?.status === "waiting"
                }
                streaming={chatLive()}
                pendingTranscriptSend={props.appStore.state.pendingSends[props.sessionId]?.some(send => send.kind === "prompt")}
                stopping={stopping()}
                askPending={Boolean(pendingAsk())}
                askAnswerReady={askAnswerReady()}
                askChoiceEnterTarget={askChoiceEnterTarget()}
                approvalRedirect={Boolean(approvalRedirectCheckpoint())}
                activityLabel={stopping() ? "Stopping…" : composingLabel() ?? thinkingLabel()}
                turnClock={effectiveTurnClock()}
                externalContent={sessionHoldsExternalContent()}
                sendBlocked={sendBlocked()}
                onSend={handleComposerSend}
                onStop={props.onStop}
              />
              </>
            }
          />
  ) };
}
