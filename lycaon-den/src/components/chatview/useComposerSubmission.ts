import { createSignal } from "solid-js";
import type {
  PromptAttachmentPart,
  PromptRecovery,
  PromptReferencePart,
  PromptSecretReferencePart,
} from "../../api/types.ts";
import {
  attachmentTurnBytes,
  composerAttachmentCapabilities,
  rejectMessageForCode,
  type ComposerPendingAttachment,
} from "../../chat/composer/composer-attachments.ts";
import { pendingAttachmentsForSession } from "../../chat/composer/composer-attachment-store.ts";
import {
  cancelSubmittedComposerConsume,
  captureSubmittedComposerOrigin,
  consumeComposerDocument,
  removeComposerDocumentAttachment,
  stageComposerMutation,
  updateComposerDocumentDraft,
} from "../../chat/composer/composer-document-store.ts";
import { composerDraftForSession, flushComposerDraftsToDisk } from "../../chat/composer/composer-drafts.ts";
import {
  INLINE_TEXT_TOO_LARGE_MESSAGE,
  inlineTextWithinLimit,
} from "../../chat/composer/large-text-paste.ts";
import { promptPartsFromPendingAttachments } from "../../chat/composer/prompt-parts.ts";
import { recordSentPrompt } from "../../chat/composer/prompt-recall.ts";
import type { ChatDestination } from "../../chat/composer/shared-composer-document.ts";
import { clearRevealHighlight } from "../../chat/transcript/presentation/reveal-highlight.ts";

type ComposerSendConsumption = "all" | "text-only" | "none";

export type ComposerSendResult =
  | boolean
  | void
  | { consumed: ComposerSendConsumption; clearSecrets?: boolean };

export type ComposerSendPayload = {
  recoveryContinuationId?: string;
  recovery?: PromptRecovery;
  text: string;
  attachments?: PromptAttachmentPart[];
  references?: PromptReferencePart[];
  secrets?: PromptSecretReferencePart[];
  /** Fires after the pending submission is visible. */
  onPendingSend?: (destination: "transcript" | "queue") => void;
  attachmentLabels?: readonly string[];
};

type UseComposerSubmissionOptions = {
  sessionId: () => string;
  destination: () => ChatDestination;
  destinationKey: (target?: ChatDestination) => string;
  currentDraft: () => string;
  sendableAttachments: () => ComposerPendingAttachment[];
  hasRejectChips: () => boolean;
  hasPastedTextUploads: () => boolean;
  sendBlocked: () => boolean;
  decisionSend: () => boolean;
  askAnswerReady: () => boolean;
  emptySubmitEnabled: () => boolean;
  onSend: (payload: ComposerSendPayload) => ComposerSendResult | Promise<ComposerSendResult>;
  setComposerError: (target: ChatDestination, message: string | null) => void;
  replaceText: (next: string) => void;
  clearDraft: () => void;
  growDraft: () => void;
};

/** Owns composer submission serialization, validation, optimistic clear, and failure restoration. */
export function useComposerSubmission(options: UseComposerSubmissionOptions) {
  // Plain prompts overlap; decision sends serialize.
  const pendingSubmissions = new Map<string, number>();
  // Each draft maps to one active submission.
  const inFlightDrafts = new Map<string, Set<string>>();
  const [pendingSubmissionVersion, setPendingSubmissionVersion] = createSignal(0);

  const submitPending = () => {
    pendingSubmissionVersion();
    return (pendingSubmissions.get(options.destinationKey()) ?? 0) > 0;
  };

  const bumpSubmitPending = (target: ChatDestination, delta: 1 | -1) => {
    const targetKey = options.destinationKey(target);
    const next = (pendingSubmissions.get(targetKey) ?? 0) + delta;
    if (next <= 0) pendingSubmissions.delete(targetKey);
    else pendingSubmissions.set(targetKey, next);
    setPendingSubmissionVersion((version) => version + 1);
  };

  /** Shared submit guard used by both the send button and keyboard submit (`composer.send`). */
  const isSubmitBlockedFor = (
    draftText: string,
    pendingCount: number,
    targetKey = options.destinationKey(),
  ) => {
    pendingSubmissionVersion();
    return (
      (options.decisionSend() && (pendingSubmissions.get(targetKey) ?? 0) > 0) ||
      options.sendBlocked() ||
      options.hasPastedTextUploads() ||
      (!draftText.trim() && pendingCount === 0 && !options.askAnswerReady() && !options.emptySubmitEnabled())
    );
  };

  const submit = async () => {
    const submittedDestination = options.destination();
    const submittedKey = options.destinationKey(submittedDestination);
    const submittedDraft = options.currentDraft();
    if (inFlightDrafts.get(submittedKey)?.has(submittedDraft)) return;
    const value = submittedDraft.trim();
    const pending = options.sendableAttachments();
    if (isSubmitBlockedFor(submittedDraft, pending.length, submittedKey)) {
      return;
    }
    if (options.hasRejectChips()) {
      options.setComposerError(submittedDestination, "Remove unsupported attachments before sending");
      return;
    }
    if (!inlineTextWithinLimit(value, composerAttachmentCapabilities())) {
      options.setComposerError(submittedDestination, INLINE_TEXT_TOO_LARGE_MESSAGE);
      return;
    }
    const pendingBytes = attachmentTurnBytes(pending);
    // Restored chips defer unknown limits to host validation at send time.
    const capabilities = composerAttachmentCapabilities();
    if (
      pendingBytes > 0 &&
      capabilities &&
      (capabilities.max_turn_bytes <= 0 || pendingBytes > capabilities.max_turn_bytes)
    ) {
      options.setComposerError(submittedDestination, rejectMessageForCode("attachment_too_large"));
      return;
    }
    clearRevealHighlight();
    const { attachments: attachParts, references, secrets } =
      promptPartsFromPendingAttachments(pending);
    let submittedOrigin: ReturnType<typeof captureSubmittedComposerOrigin> | undefined;
    // Release only the submitted draft and attachments owned by this attempt.
    const clearSubmittedParts = (
      mode: "all" | "text-only",
      clearSecrets: boolean,
    ) => {
      const currentDraftMatches =
        composerDraftForSession(submittedDestination.sessionId) === submittedDraft;
      if (mode === "all") {
        const currentAttachments = pendingAttachmentsForSession(
          submittedDestination.sessionId,
        );
        const ownedIds = new Set(pending.map((attachment) => attachment.id));
        const attachmentsUnchanged =
          currentAttachments.length === pending.length &&
          currentAttachments.every((attachment) => ownedIds.has(attachment.id));
        if (currentDraftMatches && attachmentsUnchanged) {
          void consumeComposerDocument(submittedDestination, submittedOrigin, {
            eagerLocalClear: true,
          }).catch((error) => {
            options.setComposerError(
              submittedDestination,
              error instanceof Error
                ? error.message
                : "Message sent, but its staged composer state could not be cleared.",
            );
          });
          if (options.sessionId() === submittedDestination.sessionId) {
            options.replaceText("");
            options.clearDraft();
          }
          return;
        }
      }
      if (currentDraftMatches) {
        updateComposerDocumentDraft(submittedDestination, "");
        void flushComposerDraftsToDisk();
        if (options.sessionId() === submittedDestination.sessionId) {
          options.replaceText("");
          options.clearDraft();
        }
      }
      const owned =
        mode === "all"
          ? pending
          : clearSecrets
            ? pending.filter((attachment) => attachment.kind === "secret")
            : [];
      for (const attachment of owned) {
        void removeComposerDocumentAttachment(submittedDestination, attachment.id);
      }
    };
    let eagerCleared = false;
    const eagerClear = () => {
      if (eagerCleared) return;
      eagerCleared = true;
      recordSentPrompt(submittedDestination.sessionId, value);
      clearSubmittedParts("all", false);
      options.setComposerError(submittedDestination, null);
    };
    // Restore a failed send once only when no newer input exists, cancelling any late consume cleanup.
    let restored = false;
    const restoreDraft = () => {
      if (!eagerCleared || restored) return;
      restored = true;
      cancelSubmittedComposerConsume(submittedOrigin);
      if (
        value &&
        composerDraftForSession(submittedDestination.sessionId) === ""
      ) {
        updateComposerDocumentDraft(submittedDestination, submittedDraft);
        if (options.sessionId() === submittedDestination.sessionId) {
          options.replaceText(submittedDraft);
          queueMicrotask(options.growDraft);
        }
      }
      if (pending.length > 0) {
        void stageComposerMutation(submittedDestination, pending);
      }
    };
    bumpSubmitPending(submittedDestination, 1);
    const inFlight = inFlightDrafts.get(submittedKey) ?? new Set<string>();
    inFlight.add(submittedDraft);
    inFlightDrafts.set(submittedKey, inFlight);
    try {
      submittedOrigin = captureSubmittedComposerOrigin(
        submittedDestination,
      );
      const rawResult = await options.onSend({
        text: value,
        attachments: attachParts.length > 0 ? attachParts : undefined,
        references: references.length > 0 ? references : undefined,
        secrets: secrets.length > 0 ? secrets : undefined,
        onPendingSend: eagerClear,
        attachmentLabels:
          pending.length > 0 ? pending.map((a) => a.name) : undefined,
      });
      const consumption: ComposerSendConsumption =
        rawResult === false
          ? "none"
          : typeof rawResult === "object" && rawResult !== null
            ? rawResult.consumed
            : "all";
      const clearSecrets =
        typeof rawResult === "object" && rawResult !== null
          ? Boolean(rawResult.clearSecrets)
          : false;
      if (consumption === "none") {
        restoreDraft();
        return;
      }
      if (eagerCleared) return;

      // Non-prompt sends clear after resolution only if the submitted revision is still current.
      recordSentPrompt(submittedDestination.sessionId, value);
      if (consumption === "all") {
        const draftUnchanged =
          composerDraftForSession(submittedDestination.sessionId) === submittedDraft;
        const attachmentsUnchanged =
          pendingAttachmentsForSession(submittedDestination.sessionId)
            .map((attachment) => attachment.id)
            .join("\0") === submittedOrigin.attachmentIds.join("\0");
        if (draftUnchanged && attachmentsUnchanged) {
          void consumeComposerDocument(submittedDestination, submittedOrigin)
            .then((cleared) => {
              if (!cleared) return;
              options.setComposerError(submittedDestination, null);
              if (
                options.sessionId() === submittedDestination.sessionId &&
                composerDraftForSession(submittedDestination.sessionId) === ""
              ) {
                options.replaceText("");
                options.clearDraft();
              }
            })
            .catch((error) => {
              options.setComposerError(
                submittedDestination,
                error instanceof Error
                  ? error.message
                  : "Message sent, but its staged composer state could not be cleared.",
              );
            });
          return;
        }
      }
      clearSubmittedParts(consumption, clearSecrets);
      options.setComposerError(submittedDestination, null);
    } catch {
      restoreDraft();
      options.setComposerError(submittedDestination, "Message could not be sent. Try again.");
    } finally {
      inFlight.delete(submittedDraft);
      if (inFlight.size === 0) inFlightDrafts.delete(submittedKey);
      bumpSubmitPending(submittedDestination, -1);
    }
  };

  return {
    submitPending,
    isSubmitBlockedFor,
    submit,
  };
}
