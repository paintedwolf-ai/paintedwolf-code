import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { RewindPreviewResponse } from "../../api/types.ts";
import { createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import type { MessageRecoveryHandlers } from "../transcript/UserBubble.tsx";
import {
  clearUnfinishedRewind,
  completeCommittedRewind,
  hasIntendedAttachmentSet,
  hasRetryableRewindWork,
  isRewindRestorationComplete,
  lastRewindAnchorId,
  rewindIncompleteMessage,
  runRewind,
  setUnfinishedRewind,
  unfinishedRewindForSession,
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
import { copyToClipboard } from "../../utils/clipboard.ts";
import type { Accessor, Setter } from "solid-js";
import type { ChatViewProps } from "./chat-view-props.ts";
import type { ComposerSendPayload } from "./Composer.tsx";
import { API_ERROR_CODE, MESSAGE_ROLE } from "../../api/vocab.generated.ts";

function isDefinitivePreCommitRewindError(err: unknown): err is LycaonApiError {
  return err instanceof LycaonApiError && !err.retryable;
}

function hasUnsentComposerContent(sessionId: string): boolean {
  return (
    composerDraftForSession(sessionId).trim().length > 0 ||
    pendingAttachmentsForSession(sessionId).length > 0
  );
}

type RecoveryOptions = {
  chatLive: Accessor<boolean>;
  sendWithStreamFollow: (payload: ComposerSendPayload) => Promise<boolean | void>;
  /** Direct prompt send that bypasses interactive ask/approval/workflow reinterpretation. */
  sendPromptWithStreamFollow?: (payload: ComposerSendPayload) => Promise<boolean | void>;
  /** True when a pending ask, approval redirect, or armed workflow owns composer submission. */
  hasPromptOwner?: Accessor<boolean>;
  setComposerRehydrate: Setter<number>;
  setComposerRefocus: Setter<number>;
};

export function createChatViewRecovery(props: ChatViewProps, options: RecoveryOptions) {
  const {
    chatLive,
    sendWithStreamFollow,
    sendPromptWithStreamFollow,
    hasPromptOwner,
    setComposerRehydrate,
    setComposerRefocus,
  } = options;
  const [draftTarget, setDraftTarget] = createSignal<{
    sessionId: string;
    target: RecoveryTarget;
  } | null>(null);
  const [draftError, setDraftError] = createSignal<{
    sessionId: string;
    message: string;
  } | null>(null);
  const [recoverBusy, setRecoverBusy] = createSignal(false);
  const [recoverPreview, setRecoverPreview] = createSignal<RewindPreviewResponse | null>(null);
  const [recoverPreviewLoading, setRecoverPreviewLoading] = createSignal(false);
  const [recoverPreviewRevision, setRecoverPreviewRevision] = createSignal(0);
  let lastPreviewRevision = 0;
  let disposed = false;
  onCleanup(() => {
    disposed = true;
  });

  const unfinished = createMemo(() => unfinishedRewindForSession(props.sessionId));
  const recoverTarget = createMemo((): RecoveryTarget | null => {
    const active = unfinished();
    if (active) return active.target;
    const draft = draftTarget();
    return draft && draft.sessionId === props.sessionId ? draft.target : null;
  });
  const recoverError = createMemo((): string | null => {
    const active = unfinished();
    if (active) return active.error;
    const err = draftError();
    return err && err.sessionId === props.sessionId ? err.message : null;
  });
  const committedRecovery = createMemo((): RewindRestorationState | null => {
    const active = unfinished();
    return active?.phase === "committed_local" ? active.state : null;
  });
  const canReplayRecovery = createMemo(
    () => unfinished()?.phase === "pending_host",
  );
  const committedContinueOnly = createMemo(() => {
    const committed = committedRecovery();
    return committed !== null && !hasRetryableRewindWork(committed);
  });
  const replacesUnsentComposer = createMemo(
    () =>
      !committedRecovery() &&
      Boolean(recoverTarget()) &&
      hasUnsentComposerContent(props.sessionId),
  );

  const setRecoverTarget = (next: RecoveryTarget | null) => {
    if (next === null) {
      if (draftTarget()?.sessionId === props.sessionId) setDraftTarget(null);
      return;
    }
    setDraftTarget({ sessionId: props.sessionId, target: next });
  };
  const setRecoverError = (next: string | null) => {
    if (next === null) {
      if (draftError()?.sessionId === props.sessionId) setDraftError(null);
      return;
    }
    setDraftError({ sessionId: props.sessionId, message: next });
  };

  createEffect(() => {
    const rev = recoverPreviewRevision();
    return {
      rev,
      active: unfinished(),
      draft: draftTarget(),
      sessionId: props.sessionId,
    };
  }, ({ rev, active, draft, sessionId }) => untrack(() => {
    if (active?.phase === "committed_local") {
      // Never re-preview an anchor that has already been rewound on the host.
      lastPreviewRevision = rev;
      setRecoverPreview(null);
      setRecoverPreviewLoading(false);
      return;
    }
    if (active?.phase === "pending_host") {
      // Do not auto-preview a pending replay unless the user explicitly refreshes.
      if (rev === lastPreviewRevision) {
        setRecoverPreviewLoading(false);
        return;
      }
      lastPreviewRevision = rev;
      setRecoverPreview(null);
      const client = getLycaonClient();
      if (!client) {
        setRecoverPreviewLoading(false);
        return;
      }
      let live = true;
      setRecoverPreviewLoading(true);
      void client.previewSessionRewind(sessionId, { message_id: active.target.messageId })
        .then((preview) => { if (live) setRecoverPreview(preview); })
        .catch(() => undefined)
        .finally(() => { if (live) setRecoverPreviewLoading(false); });
      return () => { live = false; };
    }
    lastPreviewRevision = rev;
    setRecoverPreview(null);
    if (draftError()?.sessionId === sessionId) setDraftError(null);
    if (!draft || draft.sessionId !== sessionId) {
      setRecoverPreviewLoading(false);
      return;
    }
    const client = getLycaonClient();
    if (!client) {
      setRecoverPreviewLoading(false);
      setDraftError({ sessionId, message: "The host is unavailable." });
      return;
    }
    let live = true;
    setRecoverPreviewLoading(true);
    void client.previewSessionRewind(sessionId, { message_id: draft.target.messageId })
      .then((preview) => { if (live) setRecoverPreview(preview); })
      .catch((error: unknown) => {
        if (live) {
          setDraftError({
            sessionId,
            message: error instanceof Error ? error.message : "Could not preview this rewind.",
          });
        }
      })
      .finally(() => { if (live) setRecoverPreviewLoading(false); });
    return () => { live = false; };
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
      clearUnfinishedRewind(props.sessionId);
      setDraftError(null);
      setDraftTarget({
        sessionId: props.sessionId,
        target: { action: "edit", messageId, text, operationId: crypto.randomUUID() },
      });
    },
    onRewind: (messageId, text) => {
      clearUnfinishedRewind(props.sessionId);
      setDraftError(null);
      setDraftTarget({
        sessionId: props.sessionId,
        target: { action: "rewind", messageId, text, operationId: crypto.randomUUID() },
      });
    },
    onCopy: (text) => void copyToClipboard(text),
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

  const isOriginalRouteOwned = (destination: { projectId: string; sessionId: string }): boolean =>
    !disposed &&
    props.projectId === destination.projectId &&
    props.sessionId === destination.sessionId &&
    !chatLive() &&
    !(hasPromptOwner?.() ?? false);

  const submitRestoredAsk = async (
    outcome: RewindRestorationState,
    target: RecoveryTarget,
  ): Promise<boolean> => {
    const { destination, restoredPrompt, pending } = outcome;
    if (restoredPrompt === null || outcome.userEditedDuringRestore) return false;
    if (!isOriginalRouteOwned(destination)) return false;

    const value = restoredPrompt.trim();
    if (!value && pending.length === 0) return false;

    // Require positive evidence that the composer still holds the intended restored state.
    const capturedDraft = composerDraftForSession(destination.sessionId);
    if (capturedDraft !== restoredPrompt) return false;
    if (!hasIntendedAttachmentSet(destination.sessionId, pending)) return false;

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
    const capturedAttachmentIds = pendingAttachmentsForSession(destination.sessionId)
      .map((attachment) => attachment.id)
      .join("\0");

    let consumed = false;
    const pendingRemovals: Promise<void>[] = [];
    const consumeOnce = () => {
      if (consumed) return;
      consumed = true;
      recordSentPrompt(destination.sessionId, value);
      if (composerDraftForSession(destination.sessionId) === capturedDraft) {
        updateComposerDocumentDraft(destination, "");
        void flushComposerDraftsToDisk();
      }
      for (const attachment of pending) {
        pendingRemovals.push(removeComposerDocumentAttachment(destination, attachment.id));
      }
      if (props.sessionId === destination.sessionId) {
        setComposerRehydrate((n) => n + 1);
      }
    };

    const restoreIfFailed = async (): Promise<void> => {
      if (!consumed) return;
      if (pendingRemovals.length > 0) {
        await Promise.allSettled(pendingRemovals);
      }
      if (
        capturedDraft &&
        composerDraftForSession(destination.sessionId) === ""
      ) {
        updateComposerDocumentDraft(destination, capturedDraft);
      }
      if (pending.length > 0) {
        let restage: { ok: true } | { ok: false; reason: string };
        try {
          restage = await stageComposerMutation(destination, pending);
        } catch {
          restage = { ok: false, reason: "Could not stage content in that chat." };
        }
        if (!restage.ok) {
          const failed: RewindRestorationState = {
            ...outcome,
            staging: { ok: false, reason: restage.reason },
          };
          setUnfinishedRewind({
            phase: "committed_local",
            sessionId: destination.sessionId,
            target: { ...target, text: outcome.restoredPrompt ?? target.text },
            state: failed,
            error: rewindIncompleteMessage(failed),
          });
        }
      }
      if (!disposed && props.sessionId === destination.sessionId) {
        setComposerRehydrate((n) => n + 1);
      }
    };

    const dispatchSend = sendPromptWithStreamFollow ?? sendWithStreamFollow;
    try {
      const keepDraft =
        (await dispatchSend({
          text: value,
          attachments: attachments.length > 0 ? attachments : undefined,
          references: references.length > 0 ? references : undefined,
          secrets: secrets.length > 0 ? secrets : undefined,
          onPendingSend: consumeOnce,
          attachmentLabels:
            pending.length > 0 ? pending.map((a) => a.name) : undefined,
        })) === false;
      if (keepDraft) {
        await restoreIfFailed();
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
      await restoreIfFailed();
      return false;
    }
  };

  /** Sends a host rewind and records per-chat unfinished state on lost answer or incomplete local restore. */
  const executeHostRewind = async (
    client: LycaonClient,
    destination: { projectId: string; sessionId: string },
    target: RecoveryTarget,
    planDigest: string,
  ): Promise<RewindRestorationState | null> => {
    setUnfinishedRewind({
      phase: "pending_host",
      sessionId: destination.sessionId,
      target,
      planDigest,
      error: null,
    });
    if (draftTarget()?.sessionId === destination.sessionId) {
      setDraftTarget(null);
      setDraftError(null);
    }
    try {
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
        planDigest,
      );
      if (isRewindRestorationComplete(outcome)) {
        clearUnfinishedRewind(destination.sessionId);
      } else {
        setUnfinishedRewind({
          phase: "committed_local",
          sessionId: destination.sessionId,
          target: { ...target, text: outcome.restoredPrompt ?? target.text },
          state: outcome,
          error: rewindIncompleteMessage(outcome),
        });
      }
      return outcome;
    } catch (err) {
      const message = err instanceof Error ? err.message : "Could not complete that.";
      if (isDefinitivePreCommitRewindError(err)) {
        clearUnfinishedRewind(destination.sessionId);
        if (!disposed && props.sessionId === destination.sessionId) {
          setDraftTarget({ sessionId: destination.sessionId, target });
          setDraftError({ sessionId: destination.sessionId, message });
          if (
            err.code === API_ERROR_CODE.REWIND_PLAN_CHANGED ||
            err.code === API_ERROR_CODE.REWIND_BLOCKED
          ) {
            setRecoverPreviewRevision((n) => n + 1);
          }
        }
      } else {
        setUnfinishedRewind({
          phase: "pending_host",
          sessionId: destination.sessionId,
          target,
          planDigest,
          error: message,
        });
      }
      return null;
    }
  };

  const rewindAndRetryLastAsk = () => {
    const messages = props.appStore.state.messages;
    const id = lastAskId();
    const ask = id ? messages.find((m) => m.id === id) : undefined;
    const text = ask?.content?.trim() ?? "";
    const hasStructuredParts =
      (ask?.content_parts?.length ?? 0) > 0 || (ask?.artifact_ids?.length ?? 0) > 0;
    const client = getLycaonClient();
    if (!id || (!text && !hasStructuredParts) || !client || chatLive()) return undefined;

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

      // When the composer already holds unsent text or files, ask before replacing them.
      if (hasUnsentComposerContent(destination.sessionId)) {
        clearUnfinishedRewind(destination.sessionId);
        if (!disposed && props.sessionId === destination.sessionId) {
          setDraftError(null);
          setDraftTarget({ sessionId: destination.sessionId, target });
        }
        return;
      }

      let preview: RewindPreviewResponse;
      try {
        preview = await client.previewSessionRewind(destination.sessionId, { message_id: id });
      } catch {
        if (!disposed && props.sessionId === destination.sessionId) {
          setDraftTarget({ sessionId: destination.sessionId, target });
        }
        return;
      }
      if (!preview.plan_digest || preview.issues.length > 0) {
        if (!disposed && props.sessionId === destination.sessionId) {
          setDraftTarget({ sessionId: destination.sessionId, target });
        }
        return;
      }

      const outcome = await executeHostRewind(
        client,
        destination,
        target,
        preview.plan_digest,
      );
      if (!outcome || disposed) return;

      if (props.sessionId === destination.sessionId && props.projectId === destination.projectId) {
        setComposerRehydrate((n) => n + 1);
        setComposerRefocus((n) => n + 1);
      }
      if (!isRewindRestorationComplete(outcome)) return;
      if (outcome.userEditedDuringRestore) return;
      const capabilities = composerAttachmentCapabilities();
      const pendingBytes = attachmentTurnBytes(outcome.pending);
      if (
        pendingBytes > 0 &&
        capabilities &&
        (capabilities.max_turn_bytes <= 0 || pendingBytes > capabilities.max_turn_bytes)
      ) {
        setUnfinishedRewind({
          phase: "committed_local",
          sessionId: destination.sessionId,
          target: { ...target, text: outcome.restoredPrompt ?? target.text },
          state: outcome,
          error: rejectMessageForCode("attachment_too_large"),
        });
        return;
      }
      await submitRestoredAsk(outcome, target);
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
    const sessionId = props.sessionId;
    const projectId = props.projectId;
    const client = getLycaonClient();
    const active = unfinishedRewindForSession(sessionId);

    // 1. Committed on host: finish locally only, never ask the host again.
    if (active?.phase === "committed_local") {
      if (!hasRetryableRewindWork(active.state)) {
        clearUnfinishedRewind(sessionId);
        if (!disposed && props.sessionId === sessionId) {
          setComposerRefocus((n) => n + 1);
        }
        return;
      }
      if (!client) return;
      setRecoverBusy(true);
      try {
        const next = await completeCommittedRewind(
          {
            client,
            appStore: props.appStore,
            projectId: active.state.destination.projectId,
            sessionId: active.state.destination.sessionId,
            projectDir: props.projectDir,
            projects: props.projects.state.projects,
          },
          active.state,
        );
        if (!disposed && props.sessionId === active.state.destination.sessionId) {
          setComposerRehydrate((n) => n + 1);
        }
        if (isRewindRestorationComplete(next)) {
          clearUnfinishedRewind(active.state.destination.sessionId);
          if (!disposed && props.sessionId === active.state.destination.sessionId) {
            setComposerRefocus((n) => n + 1);
          }
        } else {
          setUnfinishedRewind({
            phase: "committed_local",
            sessionId: active.state.destination.sessionId,
            target: active.target,
            state: next,
            error: rewindIncompleteMessage(next),
          });
        }
      } finally {
        setRecoverBusy(false);
      }
      return;
    }

    if (!client) return;

    // 2. Sent without answer: replay the exact operation id, even without a preview.
    if (active?.phase === "pending_host") {
      setRecoverBusy(true);
      try {
        const outcome = await executeHostRewind(
          client,
          { projectId, sessionId },
          active.target,
          active.planDigest,
        );
        if (outcome && !disposed && props.sessionId === sessionId) {
          setComposerRehydrate((n) => n + 1);
          if (isRewindRestorationComplete(outcome)) {
            setComposerRefocus((n) => n + 1);
          }
        }
      } finally {
        setRecoverBusy(false);
      }
      return;
    }

    // 3. Fresh confirmation: requires a clean preview.
    const draft = draftTarget();
    const preview = recoverPreview();
    if (
      !draft ||
      draft.sessionId !== sessionId ||
      !preview?.plan_digest ||
      preview.issues.length > 0
    ) {
      return;
    }
    setRecoverBusy(true);
    try {
      const outcome = await executeHostRewind(
        client,
        { projectId, sessionId },
        draft.target,
        preview.plan_digest,
      );
      if (outcome && !disposed && props.sessionId === sessionId) {
        setComposerRehydrate((n) => n + 1);
        if (isRewindRestorationComplete(outcome)) {
          setComposerRefocus((n) => n + 1);
        }
      }
    } finally {
      setRecoverBusy(false);
    }
  };

  const cancelRecovery = () => {
    clearUnfinishedRewind(props.sessionId);
    if (draftTarget()?.sessionId === props.sessionId) setDraftTarget(null);
    if (draftError()?.sessionId === props.sessionId) setDraftError(null);
  };

  return {
    recoverTarget,
    setRecoverTarget,
    recoverBusy,
    recoverPreview,
    recoverPreviewLoading,
    setRecoverPreviewRevision,
    canReplayRecovery,
    committedContinueOnly,
    replacesUnsentComposer,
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
