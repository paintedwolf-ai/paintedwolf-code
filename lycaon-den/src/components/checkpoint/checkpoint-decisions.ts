import { createCheckpointSubmission } from "./checkpoint-submission.ts";
import { planReviewPathSkip } from "./review-path-skip.ts";
import type { ContentSkipSelection } from "./approval-card-types.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { PendingCheckpoint } from "../../chat/checkpoint/checkpoint-model.ts";
import { sessionScope } from "../../notices/notice-scope.ts";
import { resolveContentApply, resolveToolApproval } from "../../chat/checkpoint/checkpoint-actions.ts";
import { composerDraftForSession, flushComposerDraftsToDisk } from "../../chat/composer/composer-drafts.ts";
import { pendingAttachmentsForSession } from "../../chat/composer/composer-attachment-store.ts";
import { promptPartsFromPendingAttachments } from "../../chat/composer/prompt-parts.ts";
import { removeComposerDocumentAttachment, replaceComposerDocumentDraft } from "../../chat/composer/composer-document-store.ts";

function normalizeContentSelection(
  checkpoint: PendingCheckpoint,
  selection?: ContentSkipSelection,
): ContentSkipSelection | null {
  const hunks = checkpoint.content_apply?.hunks ?? [];
  if (hunks.length === 0) {
    if (selection?.decision === "approve_partial" && (!selection.approvedHunks || selection.approvedHunks.length === 0)) {
      return null;
    }
    return { decision: "approve" };
  }
  if (!selection) {
    return { decision: "approve" };
  }
  if (selection.decision === "approve_partial") {
    const chosen = (selection.approvedHunks ?? []).filter((id) => id.trim() !== "");
    if (chosen.length === 0) return null;
    if (chosen.length === hunks.length && hunks.every((h) => chosen.includes(h.id))) {
      return { decision: "approve" };
    }
    return { decision: "approve_partial", approvedHunks: chosen };
  }
  if (selection.approvedHunks !== undefined && selection.approvedHunks.length === 0) {
    return null;
  }
  return { decision: "approve" };
}

type Dependencies = {
  client: Pick<LycaonClient, "resolveCheckpoint" | "getReviewSettings" | "updateReviewSettings">;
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

  const onContentApply = (checkpoint: PendingCheckpoint, body: { decision: "approve" | "reject" | "approve_partial"; approvedHunks?: string[]; withGuidance?: boolean }) => {
    if (body.decision !== "reject") {
      const normalized = normalizeContentSelection(checkpoint, {
        decision: body.decision,
        approvedHunks: body.approvedHunks,
      });
      if (!normalized) return Promise.resolve();
      return submit(checkpoint, false, () =>
        resolveContentApply(dependencies.client, checkpoint, normalized.decision, {
          approvedHunks: normalized.approvedHunks,
        }),
      );
    }
    return submit(checkpoint, Boolean(body.withGuidance), (captured) =>
      resolveContentApply(dependencies.client, checkpoint, "reject", {
        guidance: captured.draft.trim() || undefined,
        secrets: captured.secrets,
      }),
    );
  };

  const skipReviewPath = async (
    checkpoint: PendingCheckpoint,
    mode: "day" | "always",
    selection?: ContentSkipSelection,
  ) => {
    if (submissions.pending(checkpoint.checkpointId)) return;
    const path = checkpoint.content_apply?.path?.trim();
    const tool = checkpoint.content_apply?.tool?.trim() || "write";
    const projectId = dependencies.projectId();
    if (!path || !projectId) return;
    const normalized = normalizeContentSelection(checkpoint, selection);
    if (!normalized) return;
    dependencies.onStart(checkpoint.checkpointId);
    let plannedReviewPaths: ReturnType<typeof planReviewPathSkip> | undefined;
    const completed = await submissions.run(checkpoint.checkpointId, scope(checkpoint, projectId), async () => {
      const current = await dependencies.client.getReviewSettings(projectId);
      const plan = planReviewPathSkip(current.review_paths, tool, path, mode);
      if (!plan.safe) {
        throw new Error("Path-only review skip cannot be represented without weakening broader review rules.");
      }
      plannedReviewPaths = plan;
      await resolveContentApply(dependencies.client, checkpoint, normalized.decision, {
        approvedHunks: normalized.approvedHunks,
      });
    });
    if (completed && plannedReviewPaths?.safe) {
      try {
        await dependencies.client.updateReviewSettings({ review_paths: plannedReviewPaths.reviewPaths }, projectId);
      } catch (error) {
        dependencies.reportError(error);
      }
    }
  };

  return { ...submissions, onToolApproval, onContentApply, skipReviewPath };
}
