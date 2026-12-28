import type { RewindPreviewResponse } from "../../api/types.ts";
import { createEffect, createMemo, createSignal, untrack } from "solid-js";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import type { MessageRecoveryHandlers } from "../transcript/UserBubble.tsx";
import {
  completeCommittedRewind,
  isRewindRestorationComplete,
  lastRewindAnchorId,
  rewindIncompleteMessage,
  runRewind,
  type RecoveryTarget,
  type RewindRestorationState,
} from "../../chat/recovery/session-recovery.ts";
import {
  attachmentTurnBytes,
  composerAttachmentCapabilities,
  rejectMessageForCode,
} from "../../chat/composer/composer-attachments.ts";
import { pendingAttachmentsForSession } from "../../chat/composer/composer-attachment-store.ts";
import {
  composerDraftForSession,
  flushComposerDraftsToDisk,
} from "../../chat/composer/composer-drafts.ts";
import {
  consumeComposerDocument,
  removeComposerDocumentAttachment,
  stageComposerMutation,
  updateComposerDocumentDraft,
} from "../../chat/composer/composer-document-store.ts";
import { promptPartsFromPendingAttachments } from "../../chat/composer/prompt-parts.ts";
import { recordSentPrompt } from "../../chat/composer/prompt-recall.ts";
import { registerSessionPromptActions } from "../../notices/notice-actions.ts";
import { copyTextToClipboard } from "../../utils/clipboard.ts";
import type { Accessor, Setter } from "solid-js";
import type { ChatViewProps } from "./chat-view-props.ts";
import type { ComposerSendPayload } from "./Composer.tsx";
import { MESSAGE_ROLE } from "../../api/vocab.generated.ts";

type RecoveryOptions = {
  chatLive: Accessor<boolean>;
  sendWithStreamFollow: (payload: ComposerSendPayload) => Promise<boolean | void>;
  setComposerRehydrate: Setter<number>;
  setComposerRefocus: Setter<number>;
};

export function createChatViewRecovery(props: ChatViewProps, options: RecoveryOptions) {
  const { chatLive, sendWithStreamFollow, setComposerRehydrate, setComposerRefocus } = options;
  const [recoverTarget, setRecoverTarget] = createSignal<RecoveryTarget | null>(
    null,
  );
  const [recoverError, setRecoverError] = createSignal<string | null>(null);
  const [recoverBusy, setRecoverBusy] = createSignal(false);
  const [recoverPreview, setRecoverPreview] = createSignal<RewindPreviewResponse | null>(null);
  const [recoverPreviewLoading, setRecoverPreviewLoading] = createSignal(false);
  const [recoverPreviewRevision, setRecoverPreviewRevision] = createSignal(0);
  const [committedRecovery, setCommittedRecovery] =
    createSignal<RewindRestorationState | null>(null);

  createEffect(() => {
    recoverPreviewRevision();
    return { target: recoverTarget(), sessionId: props.sessionId };
  }, ({ target, sessionId }) => untrack(() => {
    const committed = committedRecovery();
    if (committed && target && committed.destination.sessionId === sessionId) {
      // Never re-preview an anchor that has already been rewound on the host.
      setRecoverPreview(null);
      setRecoverPreviewLoading(false);
      return;
    }
    if (committed) setCommittedRecovery(null);
    setRecoverPreview(null);
    setRecoverError(null);
    if (!target) { setRecoverPreviewLoading(false); return; }
    const client = getLycaonClient();
    if (!client) { setRecoverPreviewLoading(false); setRecoverError("The host is unavailable."); return; }
    let active = true;
    setRecoverPreviewLoading(true);
    void client.previewSessionRewind(sessionId, { message_id: target.messageId })
      .then((preview) => { if (active) setRecoverPreview(preview); })
      .catch((error: unknown) => { if (active) setRecoverError(error instanceof Error ? error.message : "Could not preview this rewind."); })
      .finally(() => { if (active) setRecoverPreviewLoading(false); });
    return () => { active = false; };
  }, false));
  const lastAskId = createMemo(() =>
    lastRewindAnchorId(props.appStore.state.messages),
  );

  const turnHasProgress = createMemo(() => {
    const messages = props.appStore.state.messages;
    const anchorId = lastAskId();
    if (!anchorId) return false;
    const anchorIdx = messages.findIndex((m) => m.id === anchorId);
    if (anchorIdx === -1) return false;
    for (let i = anchorIdx + 1; i < messages.length; i++) {
      const m = messages[i];
      if (m && (m.role === MESSAGE_ROLE.ASSISTANT || m.role === MESSAGE_ROLE.TOOL || (m.tool_calls && m.tool_calls.length > 0))) {
        return true;
      }
    }
    return false;
  });

  // Persistent row actions keep turn-state changes from resizing rows.
  const recovery: MessageRecoveryHandlers = {
    held: chatLive,
    onEdit: (messageId, text) => {
      setCommittedRecovery(null);
      setRecoverTarget({ action: "edit", messageId, text, operationId: crypto.randomUUID() });
    },
    onRewind: (messageId, text) => {
      setCommittedRecovery(null);
      setRecoverTarget({ action: "rewind", messageId, text, operationId: crypto.randomUUID() });
    },
    onCopy: (text) => void copyTextToClipboard(text),
  };

  const recoveryAction = (action: "continue" | "retry", text: string) => {
    const afterMessageId = props.appStore.state.messages.at(-1)?.id;
    if (!afterMessageId) return undefined;
    return () => sendWithStreamFollow({
      text, recovery: { action, after_message_id: afterMessageId },
    });
  };

  const retryLastAsk = () => {
    const messages = props.appStore.state.messages;
    const id = lastAskId();
    const ask = id ? messages.find((m) => m.id === id) : undefined;
    const text = ask?.content?.trim();
    if (!text || chatLive()) return undefined;
    return recoveryAction("retry", text);
  };

  const keepGoingLastAsk = () => {
    if (chatLive()) return undefined;
    return recoveryAction("continue", "Keep going");
  };

  const submitRestoredAsk = async (
    outcome: RewindRestorationState,
  ): Promise<boolean> => {
    const { destination, restoredPrompt, pending } = outcome;
    const value = restoredPrompt.trim();
    if (!value && pending.length === 0) return false;

    const capabilities = composerAttachmentCapabilities();
    const pendingBytes = attachmentTurnBytes(pending);
    if (
      pendingBytes > 0 &&
      capabilities &&
      (capabilities.max_turn_bytes <= 0 || pendingBytes > capabilities.max_turn_bytes)
    ) {
      return false;
    }

    const { attachments, references, secrets } =
      promptPartsFromPendingAttachments(pending);
    const capturedDraft = composerDraftForSession(destination.sessionId);
    const capturedAttachmentIds = pendingAttachmentsForSession(destination.sessionId)
      .map((attachment) => attachment.id)
      .join("\0");

    let consumed = false;
    const consumeOnce = () => {
      if (consumed) return;
      consumed = true;
      recordSentPrompt(destination.sessionId, value);
      if (composerDraftForSession(destination.sessionId) === capturedDraft) {
        updateComposerDocumentDraft(destination, "");
        void flushComposerDraftsToDisk();
      }
      for (const attachment of pending) {
        void removeComposerDocumentAttachment(destination, attachment.id);
      }
      if (props.sessionId === destination.sessionId) {
        setComposerRehydrate((n) => n + 1);
      }
    };

    const restoreIfFailed = () => {
      if (!consumed) return;
      if (
        capturedDraft &&
        composerDraftForSession(destination.sessionId) === ""
      ) {
        updateComposerDocumentDraft(destination, capturedDraft);
      }
      if (pending.length > 0) {
        void stageComposerMutation(destination, pending);
      }
      if (props.sessionId === destination.sessionId) {
        setComposerRehydrate((n) => n + 1);
      }
    };

    try {
      const keepDraft =
        (await sendWithStreamFollow({
          text: value,
          attachments: attachments.length > 0 ? attachments : undefined,
          references: references.length > 0 ? references : undefined,
          secrets: secrets.length > 0 ? secrets : undefined,
          onPendingSend: consumeOnce,
          attachmentLabels:
            pending.length > 0 ? pending.map((a) => a.name) : undefined,
        })) === false;
      if (keepDraft) {
        restoreIfFailed();
        return false;
      }
      if (consumed) return true;

      recordSentPrompt(destination.sessionId, value);
      const draftUnchanged =
        composerDraftForSession(destination.sessionId) === capturedDraft;
      const attachmentsUnchanged =
        pendingAttachmentsForSession(destination.sessionId)
          .map((attachment) => attachment.id)
          .join("\0") === capturedAttachmentIds;
      if (!draftUnchanged || !attachmentsUnchanged) return true;

      consumed = true;
      await consumeComposerDocument(destination).catch(() => undefined);
      if (props.sessionId === destination.sessionId) {
        setComposerRehydrate((n) => n + 1);
      }
      return true;
    } catch {
      restoreIfFailed();
      return false;
    }
  };

  const rewindAndRetryLastAsk = () => {
    const messages = props.appStore.state.messages;
    const id = lastAskId();
    const ask = id ? messages.find((m) => m.id === id) : undefined;
    const text = ask?.content?.trim();
    const client = getLycaonClient();
    if (!id || !text || !client || chatLive()) return undefined;

    return async () => {
      const operationId = crypto.randomUUID();
      const destination = {
        projectId: props.projectId,
        sessionId: props.sessionId,
      };
      const target: RecoveryTarget = {
        action: "rewind",
        messageId: id,
        text,
        operationId,
      };
      try {
        const preview = await client.previewSessionRewind(destination.sessionId, { message_id: id });
        if (!preview.plan_digest || preview.issues.length > 0) {
          setCommittedRecovery(null);
          setRecoverTarget(target);
          return;
        }
        const outcome = await runRewind(
          {
            client,
            appStore: props.appStore,
            projectId: destination.projectId,
            sessionId: destination.sessionId,
            projectDir: props.projectDir,
            projects: props.projects.state.projects,
          },
          target,
          preview.plan_digest,
        );
        if (props.sessionId === destination.sessionId) {
          setComposerRehydrate((n) => n + 1);
          setComposerRefocus((n) => n + 1);
        }
        if (!isRewindRestorationComplete(outcome)) {
          setCommittedRecovery(outcome);
          setRecoverTarget({ ...target, text: outcome.restoredPrompt });
          setRecoverError(rewindIncompleteMessage(outcome));
          return;
        }
        const capabilities = composerAttachmentCapabilities();
        const pendingBytes = attachmentTurnBytes(outcome.pending);
        if (
          pendingBytes > 0 &&
          capabilities &&
          (capabilities.max_turn_bytes <= 0 || pendingBytes > capabilities.max_turn_bytes)
        ) {
          setCommittedRecovery(outcome);
          setRecoverTarget({ ...target, text: outcome.restoredPrompt });
          setRecoverError(rejectMessageForCode("attachment_too_large"));
          return;
        }
        await submitRestoredAsk(outcome);
      } catch {
        setCommittedRecovery(null);
        setRecoverTarget(target);
      }
    };
  };

  createEffect(() => props.sessionId, sessionId => {
    if (!sessionId) return;
    return registerSessionPromptActions(sessionId, {
      retry: () => void retryLastAsk()?.(),
      keepGoing: id => {
        if (id) void sendWithStreamFollow({ text: "Keep going", recoveryContinuationId: id });
        else void keepGoingLastAsk()?.();
      },
      rewindAndRetry: () => void rewindAndRetryLastAsk()?.(),
    });
  });

  const confirmRecovery = async () => {
    const target = recoverTarget();
    const client = getLycaonClient();
    const committed = committedRecovery();
    if (!target || !client) return;

    if (committed) {
      setRecoverBusy(true);
      setRecoverError(null);
      try {
        const next = await completeCommittedRewind(
          {
            client,
            appStore: props.appStore,
            projectId: committed.destination.projectId,
            sessionId: committed.destination.sessionId,
            projectDir: props.projectDir,
            projects: props.projects.state.projects,
          },
          committed,
        );
        if (props.sessionId === committed.destination.sessionId) {
          setComposerRehydrate((n) => n + 1);
        }
        if (isRewindRestorationComplete(next)) {
          setCommittedRecovery(null);
          setRecoverTarget(null);
          setRecoverError(null);
          if (props.sessionId === committed.destination.sessionId) {
            setComposerRefocus((n) => n + 1);
          }
        } else {
          setCommittedRecovery(next);
          setRecoverError(rewindIncompleteMessage(next));
        }
      } catch (err) {
        setRecoverError(
          err instanceof Error ? err.message : "Could not complete that.",
        );
      } finally {
        setRecoverBusy(false);
      }
      return;
    }

    const preview = recoverPreview();
    if (!preview?.plan_digest || preview.issues.length > 0) return;
    setRecoverBusy(true);
    setRecoverError(null);
    try {
      const outcome = await runRewind(
        {
          client,
          appStore: props.appStore,
          projectId: props.projectId,
          sessionId: props.sessionId,
          projectDir: props.projectDir,
          projects: props.projects.state.projects,
        },
        target,
        preview.plan_digest,
      );
      setComposerRehydrate((n) => n + 1);
      if (isRewindRestorationComplete(outcome)) {
        setCommittedRecovery(null);
        setRecoverTarget(null);
        setRecoverError(null);
        setComposerRefocus((n) => n + 1);
      } else {
        setCommittedRecovery(outcome);
        setRecoverError(rewindIncompleteMessage(outcome));
      }
    } catch (err) {
      setRecoverError(
        err instanceof Error ? err.message : "Could not complete that.",
      );
    } finally {
      setRecoverBusy(false);
    }
  };

  const cancelRecovery = () => {
    setCommittedRecovery(null);
    setRecoverTarget(null);
    setRecoverError(null);
  };

  return {
    recoverTarget,
    setRecoverTarget,
    recoverBusy,
    recoverPreview,
    recoverPreviewLoading,
    setRecoverPreviewRevision,
    recoverError,
    setRecoverError,
    committedRecovery,
    confirmRecovery,
    cancelRecovery,
    recovery,
    turnHasProgress,
    retryLastAsk,
    keepGoingLastAsk,
    rewindAndRetryLastAsk,
  };
}
