import { pendingAttachmentsForSession } from "./composer-attachment-store.ts";
import { composerDraftForSession } from "./composer-drafts.ts";
import {
  acknowledgedComposerRevision,
  sharedComposerDocument,
  type ChatDestination,
  type SharedComposerDocument,
} from "./shared-composer-document.ts";

export type SubmittedComposerOrigin = {
  destination: ChatDestination;
  revision: number | undefined;
  draft: string;
  attachmentIds: readonly string[];
  ready: Promise<void>;
  cancelled?: boolean;
};

export function snapshotSubmittedOrigin(destination: ChatDestination): SubmittedComposerOrigin {
  return {
    destination: {
      projectId: destination.projectId,
      sessionId: destination.sessionId,
    },
    revision: sharedComposerDocument(destination)?.revision,
    draft: composerDraftForSession(destination.sessionId),
    attachmentIds: pendingAttachmentsForSession(destination.sessionId).map(
      (attachment) => attachment.id,
    ),
    ready: Promise.resolve(),
  };
}

export function noteOwnRevision(
  origin: SubmittedComposerOrigin,
  doc: SharedComposerDocument | undefined,
): void {
  const ackRevision = acknowledgedComposerRevision(doc);
  if (ackRevision === undefined) return;
  if (origin.revision === undefined || ackRevision > origin.revision) {
    origin.revision = ackRevision;
  }
}

export function matchesSubmittedOrigin(
  destination: ChatDestination,
  expected: SubmittedComposerOrigin,
): boolean {
  if (
    expected.destination.projectId !== destination.projectId ||
    expected.destination.sessionId !== destination.sessionId
  ) {
    return false;
  }
  if (composerDraftForSession(destination.sessionId) !== expected.draft) {
    return false;
  }
  const currentAttachmentIds = pendingAttachmentsForSession(
    destination.sessionId,
  ).map((attachment) => attachment.id);
  if (currentAttachmentIds.length !== expected.attachmentIds.length) {
    return false;
  }
  for (let i = 0; i < currentAttachmentIds.length; i += 1) {
    if (currentAttachmentIds[i] !== expected.attachmentIds[i]) return false;
  }
  const currentDoc = sharedComposerDocument(destination);
  if (currentDoc && currentDoc.revision !== expected.revision) {
    return false;
  }
  return true;
}
