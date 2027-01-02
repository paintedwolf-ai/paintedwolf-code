import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { RewindPreviewResponse } from "../../api/types.ts";
import { createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import type { MessageRecoveryHandlers } from "../transcript/UserBubble.tsx";
import {
  clearPersistedUnfinishedRewind,
  clearUnfinishedRewind,
  completeCommittedRewind,
  EXPIRED_REWIND_MESSAGE,
  hasIntendedAttachmentSet,
  hasRetryableRewindWork,
  isActiveUnfinishedRewind,
  isRewindExpired,
  isRewindRestorationComplete,
  isSameUnfinishedRecord,
  isSentOrCommittedRewind,
  lastRewindAnchorId,
  reopenUnfinishedRewindIfActive,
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
import { applySessionTranscriptSnapshot } from "../../chat/session/session-transcript-hydrate.ts";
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
  const [recoverPreview, setRecoverPreview] = createSignal<RewindPreviewResponse | null>(null);
  const [recoverPreviewLoading, setRecoverPreviewLoading] = createSignal(false);
  const [recoverPreviewRevision, setRecoverPreviewRevision] = createSignal(0);
  let lastPreviewRevision = 0;
  let disposed = false;
  onCleanup(() => {
    disposed = true;
  });

  const unfinished = createMemo(() => unfinishedRewindForSession(props.sessionId));
  const recoverBusy = createMemo(() => unfinished()?.running === true);
  const recoverTarget = createMemo((): RecoveryTarget | null => {
    const active = unfinished();
    return active?.dialogOpen ? active.target : null;
  });
  const recoverError = createMemo((): string | null => unfinished()?.error ?? null);
  const committedRecovery = createMemo((): RewindRestorationState | null => {
    const active = unfinished();
    return active?.phase === "committed_local" ? active.state : null;
  });
  const canReplayRecovery = createMemo(
    () => unfinished()?.phase === "pending_host",
  );
  const expiredRecovery = createMemo(
    () => unfinished()?.phase === "expired_after_reload",
  );
  const hasUnfinishedRewind = createMemo(() =>
    isActiveUnfinishedRewind(unfinished()),
  );
  const canDiscardRecovery = createMemo(() => {
    const active = unfinished();
    return isSentOrCommittedRewind(active) && !active.running;
  });
  const bannerKind = createMemo((): "none" | "running" | "reloading" | "unfinished" | "expired" => {
    const active = unfinished();
    if (!active || active.dialogOpen) return "none";
    if (active.running) {
      return active.phase === "expired_after_reload" ? "reloading" : "running";
    }
    if (active.phase === "expired_after_reload") return "expired";
    if (isSentOrCommittedRewind(active)) return "unfinished";
    return "none";
  });
  const showUnfinishedBanner = createMemo(() => bannerKind() !== "none");
  const committedContinueOnly = createMemo(() => {
    const committed = committedRecovery();
    return committed !== null && !hasRetryableRewindWork(committed);
  });
  const confirmWillSend = createMemo(() => {
    const active = unfinished();
    return (
      active !== null &&
      active.phase !== "expired_after_reload" &&
      active.autoSendAfterRewind === true
    );
  });
  const replacesUnsentComposer = createMemo(
    () =>
      !committedRecovery() &&
      Boolean(recoverTarget()) &&
      hasUnsentComposerContent(props.sessionId),
  );

  const setRecoverTarget = (next: RecoveryTarget | null) => {
    if (next === null) {
      const active = unfinishedRewindForSession(props.sessionId);
      if (active?.phase === "draft" && !active.running) clearUnfinishedRewind(props.sessionId);
      return;
    }
    if (reopenUnfinishedRewindIfActive(props.sessionId)) return;
    setUnfinishedRewind({
      phase: "draft",
      projectId: props.projectId,
      sessionId: props.sessionId,
      target: next,
      running: false,
      dialogOpen: true,
      error: null,
    });
  };
  const setRecoverError = (next: string | null) => {
    const active = unfinishedRewindForSession(props.sessionId);
    if (!active) return;
    setUnfinishedRewind({ ...active, error: next });
  };

  createEffect(() => {
    const rev = recoverPreviewRevision();
    return {
      rev,
      active: unfinished(),
      sessionId: props.sessionId,
    };
  }, ({ rev, active, sessionId }) => untrack(() => {
    if (!active || !active.dialogOpen || active.running) {
      lastPreviewRevision = rev;
      if (!active || !active.dialogOpen) setRecoverPreview(null);
      setRecoverPreviewLoading(false);
      return;
    }
    if (active.phase === "committed_local" || active.phase === "expired_after_reload") {
      // Never re-preview an anchor that has already been rewound or expired.
      lastPreviewRevision = rev;
      setRecoverPreview(null);
      setRecoverPreviewLoading(false);
      return;
    }
    if (active.phase === "pending_host") {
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
    // Draft phase: fetch a fresh preview while keeping any prior refusal message visible.
    lastPreviewRevision = rev;
    setRecoverPreview(null);
    const client = getLycaonClient();
    if (!client) {
      setRecoverPreviewLoading(false);
      setUnfinishedRewind({ ...active, error: "The host is unavailable." });
      return;
    }
    let live = true;
    setRecoverPreviewLoading(true);
    void client.previewSessionRewind(sessionId, { message_id: active.target.messageId })
      .then((preview) => { if (live) setRecoverPreview(preview); })
      .catch((error: unknown) => {
        if (live) {
          const current = unfinishedRewindForSession(sessionId);
          if (current?.phase === "draft" && current.target.operationId === active.target.operationId) {
            setUnfinishedRewind({
              ...current,
              error: error instanceof Error ? error.message : "Could not preview this rewind.",
            });
          }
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
      if (reopenUnfinishedRewindIfActive(props.sessionId)) return;
      setUnfinishedRewind({
        phase: "draft",
        projectId: props.projectId,
        sessionId: props.sessionId,
        target: { action: "edit", messageId, text, operationId: crypto.randomUUID() },
        running: false,
        dialogOpen: true,
        error: null,
      });
    },
    onRewind: (messageId, text) => {
      if (reopenUnfinishedRewindIfActive(props.sessionId)) return;
      setUnfinishedRewind({
        phase: "draft",
        projectId: props.projectId,
        sessionId: props.sessionId,
        target: { action: "rewind", messageId, text, operationId: crypto.randomUUID() },
        running: false,
        dialogOpen: true,
        error: null,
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
            projectId: destination.projectId,
            sessionId: destination.sessionId,
            target: { ...target, text: outcome.restoredPrompt ?? target.text },
            state: failed,
            autoSendAfterRewind: false,
            running: false,
            dialogOpen: true,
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

  /** Single completion handler for both manual and automatic rewinds; sends once when complete and requested. */
  const finishCommittedOutcome = async (
    destination: { projectId: string; sessionId: string },
    target: RecoveryTarget,
    outcome: RewindRestorationState,
  ): Promise<void> => {
    const activeBefore = unfinishedRewindForSession(destination.sessionId);
    if (!activeBefore || activeBefore.target.operationId !== target.operationId) return;
    const autoSendAfterRewind =
      activeBefore.phase !== "expired_after_reload" &&
      activeBefore.autoSendAfterRewind === true;

    if (!disposed && props.sessionId === destination.sessionId && props.projectId === destination.projectId) {
      setComposerRehydrate((n) => n + 1);
    }

    if (!isRewindRestorationComplete(outcome)) {
      setUnfinishedRewind({
        phase: "committed_local",
        projectId: destination.projectId,
        sessionId: destination.sessionId,
        target: { ...target, text: outcome.restoredPrompt ?? target.text },
        state: outcome,
        autoSendAfterRewind,
        running: false,
        dialogOpen: true,
        error: rewindIncompleteMessage(outcome),
      });
      return;
    }

    if (autoSendAfterRewind && !outcome.userEditedDuringRestore) {
      const capabilities = composerAttachmentCapabilities();
      const pendingBytes = attachmentTurnBytes(outcome.pending);
      if (
        pendingBytes > 0 &&
        capabilities &&
        (capabilities.max_turn_bytes <= 0 || pendingBytes > capabilities.max_turn_bytes)
      ) {
        setUnfinishedRewind({
          phase: "committed_local",
          projectId: destination.projectId,
          sessionId: destination.sessionId,
          target: { ...target, text: outcome.restoredPrompt ?? target.text },
          state: outcome,
          autoSendAfterRewind: false,
          running: false,
          dialogOpen: true,
          error: rejectMessageForCode("attachment_too_large"),
        });
        return;
      }
      try {
        await clearPersistedUnfinishedRewind(destination.sessionId);
      } catch (err) {
        if (!isSameUnfinishedRecord(destination.sessionId, target.operationId)) return;
        const detail = err instanceof Error && err.message ? ` (${err.message})` : "";
        setUnfinishedRewind({
          phase: "committed_local",
          projectId: destination.projectId,
          sessionId: destination.sessionId,
          target: { ...target, text: outcome.restoredPrompt ?? target.text },
          state: outcome,
          autoSendAfterRewind: false,
          running: false,
          dialogOpen: true,
          error: `The message was restored to the composer, but rewind completion could not be saved${detail}. Review and send it manually.`,
        });
        if (!disposed && props.sessionId === destination.sessionId && props.projectId === destination.projectId) {
          setComposerRehydrate((n) => n + 1);
          setComposerRefocus((n) => n + 1);
        }
        return;
      }
      const activeBeforeSend = unfinishedRewindForSession(destination.sessionId);
      if (!activeBeforeSend || activeBeforeSend.target.operationId !== target.operationId) return;
      const shouldSendNow =
        activeBeforeSend.phase !== "expired_after_reload" &&
        activeBeforeSend.autoSendAfterRewind === true;
      clearUnfinishedRewind(destination.sessionId);
      if (!disposed && props.sessionId === destination.sessionId && props.projectId === destination.projectId) {
        setComposerRefocus((n) => n + 1);
      }
      if (shouldSendNow) {
        await submitRestoredAsk(outcome, target);
      }
      return;
    }

    clearUnfinishedRewind(destination.sessionId);
    if (!disposed && props.sessionId === destination.sessionId && props.projectId === destination.projectId) {
      setComposerRefocus((n) => n + 1);
    }
  };

  /** Sends a host rewind and records per-chat unfinished state on refusal, lost answer, or incomplete restore. */
  const executeHostRewind = async (
    client: LycaonClient,
    destination: { projectId: string; sessionId: string },
    target: RecoveryTarget,
    planDigest: string,
    autoSendAfterRewind: boolean,
    dialogOpen: boolean,
  ): Promise<void> => {
    setUnfinishedRewind({
      phase: "pending_host",
      projectId: destination.projectId,
      sessionId: destination.sessionId,
      target,
      planDigest,
      autoSendAfterRewind,
      running: true,
      dialogOpen,
      error: null,
    });
    try {
      const outcome = await runRewind(
        {
          client,
          appStore: props.appStore,
          projectId: destination.projectId,
          sessionId: destination.sessionId,
          projectDir: props.projectDir,
          projects: props.projects.state.projects,
          shouldApply: () => isSameUnfinishedRecord(destination.sessionId, target.operationId),
        },
        target,
        planDigest,
      );
      await finishCommittedOutcome(destination, target, outcome);
    } catch (err) {
      const current = unfinishedRewindForSession(destination.sessionId);
      if (!current || current.target.operationId !== target.operationId) return;
      const keepAutoSend =
        current.phase !== "expired_after_reload" && current.autoSendAfterRewind === true;
      const message = err instanceof Error ? err.message : "Could not complete that.";
      if (isDefinitivePreCommitRewindError(err)) {
        setUnfinishedRewind({
          phase: "draft",
          projectId: destination.projectId,
          sessionId: destination.sessionId,
          target,
          autoSendAfterRewind: keepAutoSend,
          running: false,
          dialogOpen: true,
          error: message,
        });
        if (
          !disposed &&
          props.sessionId === destination.sessionId &&
          (err.code === API_ERROR_CODE.REWIND_PLAN_CHANGED ||
            err.code === API_ERROR_CODE.REWIND_BLOCKED)
        ) {
          setRecoverPreviewRevision((n) => n + 1);
        }
      } else {
        setUnfinishedRewind({
          phase: "pending_host",
          projectId: destination.projectId,
          sessionId: destination.sessionId,
          target,
          planDigest,
          autoSendAfterRewind: keepAutoSend,
          running: false,
          dialogOpen: true,
          error: message,
        });
      }
    }
  };

  const rewindAndRetryLastAsk = () => {
    const existing = unfinishedRewindForSession(props.sessionId);
    if (isActiveUnfinishedRewind(existing)) {
      const sessionId = props.sessionId;
      return async () => {
        reopenUnfinishedRewindIfActive(sessionId);
      };
    }

    const messages = props.appStore.state.messages;
    const id = lastAskId();
    const ask = id ? messages.find((m) => m.id === id) : undefined;
    const text = ask?.content?.trim() ?? "";
    const hasStructuredParts =
      (ask?.content_parts?.length ?? 0) > 0 || (ask?.artifact_ids?.length ?? 0) > 0;
    const client = getLycaonClient();
    if (!id || (!text && !hasStructuredParts) || !client || chatLive()) return undefined;

    return async () => {
      const destination = {
        projectId: props.projectId,
        sessionId: props.sessionId,
      };
      if (reopenUnfinishedRewindIfActive(destination.sessionId)) return;

      const operationId = crypto.randomUUID();
      const target: RecoveryTarget = {
        action: "rewind",
        messageId: id,
        text,
        operationId,
      };

      // When the composer already holds unsent text or files, ask before replacing them.
      if (hasUnsentComposerContent(destination.sessionId)) {
        setUnfinishedRewind({
          phase: "draft",
          projectId: destination.projectId,
          sessionId: destination.sessionId,
          target,
          autoSendAfterRewind: true,
          running: false,
          dialogOpen: true,
          error: null,
        });
        return;
      }

      // Mark running before preview so a double click finds this record and reuses its operation_id.
      setUnfinishedRewind({
        phase: "draft",
        projectId: destination.projectId,
        sessionId: destination.sessionId,
        target,
        autoSendAfterRewind: true,
        running: true,
        dialogOpen: false,
        error: null,
      });

      let preview: RewindPreviewResponse;
      try {
        preview = await client.previewSessionRewind(destination.sessionId, { message_id: id });
      } catch (err) {
        if (!isSameUnfinishedRecord(destination.sessionId, operationId)) return;
        setUnfinishedRewind({
          phase: "draft",
          projectId: destination.projectId,
          sessionId: destination.sessionId,
          target,
          autoSendAfterRewind: true,
          running: false,
          dialogOpen: true,
          error: err instanceof Error ? err.message : "Could not preview this rewind.",
        });
        return;
      }
      if (!isSameUnfinishedRecord(destination.sessionId, operationId)) return;
      if (!preview.plan_digest || preview.issues.length > 0) {
        setUnfinishedRewind({
          phase: "draft",
          projectId: destination.projectId,
          sessionId: destination.sessionId,
          target,
          autoSendAfterRewind: true,
          running: false,
          dialogOpen: true,
          error: null,
        });
        return;
      }

      const currentDialogOpen = unfinishedRewindForSession(destination.sessionId)?.dialogOpen ?? false;
      await executeHostRewind(
        client,
        destination,
        target,
        preview.plan_digest,
        true,
        currentDialogOpen,
      );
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
    if (!active || active.running) return;

    // 0. Expired after reload (>=24h): never call rewindSession; reload chat transcript instead.
    if (active.phase === "expired_after_reload") {
      if (!client) return;
      setUnfinishedRewind({ ...active, running: true });
      try {
        const transcript = await client.listSessionMessages(sessionId);
        if (!isSameUnfinishedRecord(sessionId, active.target.operationId)) return;
        await applySessionTranscriptSnapshot(
          props.appStore,
          client,
          sessionId,
          props.projectDir,
          transcript,
          props.projects.state.projects,
        );
        if (!isSameUnfinishedRecord(sessionId, active.target.operationId)) return;
        clearUnfinishedRewind(sessionId);
      } catch (err) {
        if (!isSameUnfinishedRecord(sessionId, active.target.operationId)) return;
        setUnfinishedRewind({
          ...active,
          running: false,
          dialogOpen: true,
          error: err instanceof Error ? err.message : "Could not reload the chat.",
        });
      }
      return;
    }

    // 1. Committed on host: finish locally only, never ask the host again.
    if (active.phase === "committed_local") {
      if (!hasRetryableRewindWork(active.state)) {
        clearUnfinishedRewind(sessionId);
        if (!disposed && props.sessionId === sessionId) {
          setComposerRefocus((n) => n + 1);
        }
        return;
      }
      if (!client) return;
      setUnfinishedRewind({ ...active, running: true });
      const next = await completeCommittedRewind(
        {
          client,
          appStore: props.appStore,
          projectId: active.state.destination.projectId,
          sessionId: active.state.destination.sessionId,
          projectDir: props.projectDir,
          projects: props.projects.state.projects,
          shouldApply: () => isSameUnfinishedRecord(active.state.destination.sessionId, active.target.operationId),
        },
        active.state,
      );
      await finishCommittedOutcome(
        active.state.destination,
        active.target,
        next,
      );
      return;
    }

    if (!client) return;

    // 2. Sent without answer: replay the exact operation id unless 24h retention expired.
    if (active.phase === "pending_host") {
      if (isRewindExpired(active.savedAt)) {
        setUnfinishedRewind({
          phase: "expired_after_reload",
          projectId: active.projectId,
          sessionId: active.sessionId,
          target: active.target,
          savedAt: active.savedAt ?? Date.now(),
          running: false,
          dialogOpen: true,
          error: EXPIRED_REWIND_MESSAGE,
        });
        return;
      }
      await executeHostRewind(
        client,
        { projectId, sessionId },
        active.target,
        active.planDigest,
        active.autoSendAfterRewind === true,
        active.dialogOpen,
      );
      return;
    }

    // 3. Fresh confirmation: requires a clean preview.
    const preview = recoverPreview();
    if (!preview?.plan_digest || preview.issues.length > 0) {
      return;
    }
    await executeHostRewind(
      client,
      { projectId, sessionId },
      active.target,
      preview.plan_digest,
      active.autoSendAfterRewind === true,
      active.dialogOpen,
    );
  };

  const cancelRecovery = () => {
    const active = unfinishedRewindForSession(props.sessionId);
    if (!active) return;
    if (active.phase === "draft" && !active.running) {
      clearUnfinishedRewind(props.sessionId);
      return;
    }
    setUnfinishedRewind({ ...active, dialogOpen: false });
  };

  const discardRecovery = () => {
    const active = unfinishedRewindForSession(props.sessionId);
    if (!active || active.running) return;
    clearUnfinishedRewind(props.sessionId);
  };

  const reopenRecovery = () => {
    reopenUnfinishedRewindIfActive(props.sessionId);
  };

  return {
    recoverTarget,
    setRecoverTarget,
    recoverBusy,
    recoverPreview,
    recoverPreviewLoading,
    setRecoverPreviewRevision,
    canReplayRecovery,
    expiredRecovery,
    committedContinueOnly,
    replacesUnsentComposer,
    confirmWillSend,
    hasUnfinishedRewind,
    canDiscardRecovery,
    bannerKind,
    showUnfinishedBanner,
    recoverError,
    setRecoverError,
    committedRecovery,
    confirmRecovery,
    cancelRecovery,
    discardRecovery,
    reopenRecovery,
    recovery,
    turnHasProgress,
    retryLastAsk,
    keepGoingLastAsk,
    rewindAndRetryLastAsk,
  };
}
