import { createCheckpointSubmission } from "./checkpoint-submission.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { ContentReviewSkipDuration } from "../../api/types.ts";
import type { PendingCheckpoint } from "../../chat/checkpoint/checkpoint-model.ts";
import { sessionScope } from "../../notices/notice-scope.ts";
import { resolveContentApply, resolveToolApproval } from "../../chat/checkpoint/checkpoint-actions.ts";
import { composerDraftForSession, flushComposerDraftsToDisk } from "../../chat/composer/composer-drafts.ts";
import { pendingAttachmentsForSession } from "../../chat/composer/composer-attachment-store.ts";
import { promptPartsFromPendingAttachments } from "../../chat/composer/prompt-parts.ts";
import { removeComposerDocumentAttachment, replaceComposerDocumentDraft } from "../../chat/composer/composer-document-store.ts";

type Dependencies = {
  client: Pick<LycaonClient, "resolveCheckpoint">;
  sessionId: () => string;
  projectId: () => string | undefined;
  onStart: (checkpointId: string) => void;
  reportError: (error: unknown) => void;
};

/** Submits decisions and consumes their captured guidance after commitment. */
export function createCheckpointDecisions(dependencies: Dependencies) {
  const submissions = createCheckpointSubmission();
  const scope = (checkpoint: PendingCheckpoint, projectId?: string) => sessionScope(projectId ?? "", checkpoint.sessionId);

  const captureGuidance = (sessionId: string, withGuidance: boolean) => {
    if (!withGuidance) return { draft: "", secrets: [], secretAttachmentIds: [] };
    const attachments = pendingAttachmentsForSession(sessionId).filter((attachment) => attachment.kind === "secret");
    return {
      draft: composerDraftForSession(sessionId),
      secrets: promptPartsFromPendingAttachments(attachments).secrets,
      secretAttachmentIds: attachments.map((attachment) => attachment.id),
    };
  };
  type Guidance = ReturnType<typeof captureGuidance>;

  const consumeGuidance = async (captured: Guidance, sessionId: string, projectId?: string) => {
    if (!projectId || (!captured.draft.trim() && captured.secretAttachmentIds.length === 0)) return;
    if (composerDraftForSession(sessionId) !== captured.draft) return;
    try {
      await replaceComposerDocumentDraft({ projectId, sessionId }, "");
      for (const attachmentId of captured.secretAttachmentIds) {
        await removeComposerDocumentAttachment({ projectId, sessionId }, attachmentId);
      }
      await flushComposerDraftsToDisk();
    } catch (error) {
      dependencies.reportError(error);
    }
  };

  const submit = async (checkpoint: PendingCheckpoint, withGuidance: boolean, answer: (captured: Guidance) => Promise<void>) => {
    if (submissions.pending(checkpoint.checkpointId)) return;
    const sessionId = dependencies.sessionId();
    const projectId = dependencies.projectId();
    let captured: Guidance | undefined;
    dependencies.onStart(checkpoint.checkpointId);
    const completed = await submissions.run(checkpoint.checkpointId, scope(checkpoint, projectId), async () => {
      captured = captureGuidance(sessionId, withGuidance);
      await answer(captured);
    });
    if (completed && captured) await consumeGuidance(captured, sessionId, projectId);
  };

  const onToolApproval = (checkpoint: PendingCheckpoint, action: "approve" | "reject", options?: { optionId?: string; pathRungs?: number[]; withGuidance?: boolean }) =>
    submit(checkpoint, action === "reject" && Boolean(options?.withGuidance), (captured) =>
      resolveToolApproval(dependencies.client, checkpoint, action, {
        optionId: options?.optionId,
        pathRungs: options?.pathRungs,
        guidance: captured.draft.trim() || undefined,
        secrets: captured.secrets,
      }),
    );

  const onContentApply = (checkpoint: PendingCheckpoint, body: { decision: "approve" | "reject" | "approve_partial"; approvedHunks?: string[]; withGuidance?: boolean }) =>
    submit(checkpoint, body.decision === "reject" && Boolean(body.withGuidance), (captured) =>
      resolveContentApply(dependencies.client, checkpoint, body.decision, {
        approvedHunks: body.approvedHunks,
        guidance: captured.draft.trim() || undefined,
        secrets: captured.secrets,
      }),
    );

  const skipReviewPath = (checkpoint: PendingCheckpoint, skipReview: ContentReviewSkipDuration) =>
    submit(checkpoint, false, () =>
      resolveContentApply(dependencies.client, checkpoint, "approve", { skipReview }),
    );

  return { ...submissions, onToolApproval, onContentApply, skipReviewPath };
}
