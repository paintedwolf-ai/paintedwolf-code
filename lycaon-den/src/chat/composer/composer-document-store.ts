import { flushAppState } from "../../store/app-state-snapshot.ts";
/** Project/session draft and attachment synchronization boundary. */

import { untrack } from "solid-js";
import type { ComposerPendingAttachment } from "./composer-attachments.ts";
import {
  addPendingAttachments,
  clearPendingAttachments,
  pendingAttachmentsForSession,
  removePendingAttachment,
  replacePendingAttachmentsForSession,
} from "./composer-attachment-store.ts";
import {
  clearComposerDraft,
  composerDraftForSession,
  flushComposerDraftsToDisk,
  replaceComposerDraftFromShared,
  setComposerDraft,
} from "./composer-drafts.ts";
import {
  acknowledgedComposerRevision,
  applySharedComposerMutation,
  acquireSharedComposerDocumentLease,
  clearSharedComposerDocument,
  isSharedComposerClearConflict,
  publishSharedComposerDraft,
  protectSharedComposerSelection,
  removeSharedComposerAttachment,
  resolveSharedComposerDocument,
  resetSharedComposerDocumentsForTests,
  sharedComposerDocument,
  subscribeSharedComposerDocuments,
  type ChatDestination,
  type SharedComposerDocument,
} from "./shared-composer-document.ts";
import { windowViewId } from "../../platform/windows/window-subject.ts";
import { composerAttachmentCapabilities, isByteAttachment } from "./composer-attachments.ts";
import { INLINE_TEXT_TOO_LARGE_MESSAGE, inlineTextWithinLimit } from "./large-text-paste.ts";

type StageResult = { ok: true } | { ok: false; reason: string };

const DRAFT_PUBLISH_DEBOUNCE_MS = 120;
const draftPublishTimers = new Map<string, ReturnType<typeof setTimeout>>();
const pendingDrafts = new Map<string, string>();
const pendingDraftTokens = new Map<string, number>();
const localDraftChangeSeq = new Map<string, number>();
let nextDraftWriteToken = 1;
const draftPublishes = new Map<string, Promise<SharedComposerDocument | undefined>>();
const editorClaims = new Map<string, Promise<SharedComposerDocument>>();
const attachmentWrites = new Map<string, Promise<StageResult>>();
const attachmentWriteDocs = new Map<string, Promise<SharedComposerDocument | undefined>>();
let stopMirror: (() => void) | undefined;

type SubmittedComposerOrigin = {
  destination: ChatDestination;
  revision: number | undefined;
  draft: string;
  attachmentIds: readonly string[];
  ready: Promise<void>;
};

function key(destination: ChatDestination): string {
  return `${destination.projectId}\0${destination.sessionId}`;
}

function mirror(
  document: SharedComposerDocument,
  preservePendingDraft = false,
): void {
  replacePendingAttachmentsForSession(
    document.sessionId,
    document.attachments,
  );
  const documentKey = key(document);
  const pendingDraft = pendingDrafts.get(documentKey);
  if (pendingDraft !== undefined) {
    if (
      (preservePendingDraft || document.leaseClientId === windowViewId()) &&
      document.draft !== pendingDraft
    ) {
      return;
    }
    pendingDrafts.delete(documentKey);
    pendingDraftTokens.delete(documentKey);
  }
  replaceComposerDraftFromShared(document.sessionId, document.draft);
}

export function startComposerDocumentMirror(): () => void {
  stopMirror?.();
  const unsubscribe = subscribeSharedComposerDocuments(mirror);
  let stopped = false;
  const stop = () => {
    if (stopped) return;
    stopped = true;
    unsubscribe();
    if (stopMirror === stop) stopMirror = undefined;
  };
  stopMirror = stop;
  return stop;
}

function seed(destination: ChatDestination) {
  return untrack(() => ({
    ...destination,
    draft: composerDraftForSession(destination.sessionId),
    attachments: pendingAttachmentsForSession(destination.sessionId),
  }));
}

export async function ensureComposerDocument(
  destination: ChatDestination,
): Promise<SharedComposerDocument> {
  const document = await resolveSharedComposerDocument(seed(destination));
  mirror(document, true);
  return document;
}

export async function acquireComposerDocumentLease(
  destination: ChatDestination,
): Promise<SharedComposerDocument> {
  const documentKey = key(destination);
  const claim = acquireSharedComposerDocumentLease(seed(destination));
  editorClaims.set(documentKey, claim);
  try {
    const document = await claim;
    mirror(document);
    return document;
  } finally {
    if (editorClaims.get(documentKey) === claim) {
      editorClaims.delete(documentKey);
    }
  }
}

/** The project a reference chip belongs to; payload bytes belong to no project. */
function referenceProject(
  attachment: ComposerPendingAttachment,
): string | undefined {
  if (isByteAttachment(attachment)) return undefined;
  switch (attachment.kind) {
    case "path-file":
    case "path-folder":
    case "external-file":
    case "external-folder":
    case "artifact":
    case "search-hit":
    case "secret":
      return attachment.projectId.trim();
  }
}

function compatible(
  destination: ChatDestination,
  attachments: readonly ComposerPendingAttachment[],
): boolean {
  return attachments.every((attachment) => {
    const projectId = referenceProject(attachment);
    return projectId == null || projectId === destination.projectId;
  });
}

export async function stageComposerMutation(
  destination: ChatDestination,
  attachments: ComposerPendingAttachment[],
  draftPrefill?: string,
): Promise<StageResult> {
  const projectId = destination.projectId.trim();
  const sessionId = destination.sessionId.trim();
  if (!projectId || !sessionId) {
    return { ok: false, reason: "Choose a chat before attaching." };
  }
  const normalized = { projectId, sessionId };
  if (draftPrefill && !inlineTextWithinLimit(draftPrefill, composerAttachmentCapabilities())) {
    return { ok: false, reason: INLINE_TEXT_TOO_LARGE_MESSAGE };
  }
  if (!compatible(normalized, attachments)) {
    return {
      ok: false,
      reason: "Choose a chat in the same project as this reference.",
    };
  }

  const documentKey = key(normalized);
  const prior = attachmentWrites.get(documentKey);
  const write = () => applyComposerMutation(normalized, attachments, draftPrefill);
  const rawSettlement = prior ? prior.then(write, write) : write();
  const settlement = rawSettlement.then((outcome) => outcome.result);
  const docSettlement = rawSettlement.then((outcome) => outcome.document, () => undefined);
  attachmentWrites.set(documentKey, settlement);
  attachmentWriteDocs.set(documentKey, docSettlement);
  try {
    return await settlement;
  } finally {
    if (attachmentWrites.get(documentKey) === settlement) attachmentWrites.delete(documentKey);
    if (attachmentWriteDocs.get(documentKey) === docSettlement) attachmentWriteDocs.delete(documentKey);
  }
}

async function applyComposerMutation(
  destination: ChatDestination,
  attachments: ComposerPendingAttachment[],
  draftPrefill?: string,
): Promise<{ result: StageResult; document?: SharedComposerDocument }> {
  const { sessionId } = destination;
  const previousAttachments = pendingAttachmentsForSession(sessionId);
  const previousDraft = composerDraftForSession(sessionId);
  const result = addPendingAttachments(sessionId, attachments);
  if (!result.ok) return { result };
  if (result.additions.length === 0 && !draftPrefill) return { result: { ok: true } };
  if (!previousDraft.trim() && draftPrefill) {
    setComposerDraft(sessionId, draftPrefill);
  }

  try {
    const document = await applySharedComposerMutation(
      {
        ...destination,
        draft: previousDraft,
        attachments: previousAttachments,
      },
      result.additions,
      draftPrefill,
    );
    // Preserve local text until its debounced publish.
    mirror(document, true);
    await flushAppState();
    return { result: { ok: true }, document };
  } catch {
    replacePendingAttachmentsForSession(sessionId, previousAttachments);
    if (composerDraftForSession(sessionId) !== previousDraft) {
      setComposerDraft(sessionId, previousDraft);
    }
    return { result: { ok: false, reason: "Could not stage content in that chat." } };
  }
}

export async function protectComposerSelection(
  destination: ChatDestination,
  original: { draft: string; sharedDraft?: string },
  draft: string,
  attachment: ComposerPendingAttachment,
): Promise<void> {
  const checkDraft = () => {
    if (composerDraftForSession(destination.sessionId) !== original.draft) {
      throw new Error("The selected draft changed. Select it again.");
    }
  };
  checkDraft();
  const leased = await acquireComposerDocumentLease(destination);
  checkDraft();
  if (leased.draft !== original.draft && leased.draft !== original.sharedDraft) {
    cancelPendingDraft(destination);
    mirror(leased);
    throw new Error("The selected draft changed. Select it again.");
  }
  cancelPendingDraft(destination);
  const document = await protectSharedComposerSelection(destination, draft, attachment);
  mirror(document);
  await flushComposerDraftsToDisk();
}

/** Updates the local mirror before publishing the draft. */
export function updateComposerDocumentDraft(
  destination: ChatDestination,
  draft: string,
): boolean {
  if (!inlineTextWithinLimit(draft, composerAttachmentCapabilities())) return false;
  setComposerDraft(destination.sessionId, draft);
  const documentKey = key(destination);
  const token = nextDraftWriteToken++;
  pendingDrafts.set(documentKey, draft);
  pendingDraftTokens.set(documentKey, token);
  localDraftChangeSeq.set(documentKey, (localDraftChangeSeq.get(documentKey) ?? 0) + 1);
  clearTimeout(draftPublishTimers.get(documentKey));
  draftPublishTimers.set(
    documentKey,
    setTimeout(() => {
      draftPublishTimers.delete(documentKey);
      void publishPendingDraft(destination, draft, token);
    }, DRAFT_PUBLISH_DEBOUNCE_MS),
  );
  return true;
}

async function publishPendingDraft(
  destination: ChatDestination,
  draft: string,
  token: number,
): Promise<SharedComposerDocument | undefined> {
  const documentKey = key(destination);
  const task = (async (): Promise<SharedComposerDocument | undefined> => {
    await editorClaims.get(documentKey)?.catch(() => undefined);
    for (let attempt = 0; attempt < 2; attempt += 1) {
      if (pendingDraftTokens.get(documentKey) !== token) return undefined;
      try {
        const published = await publishSharedComposerDraft(destination, draft);
        if (pendingDraftTokens.get(documentKey) === token) {
          pendingDraftTokens.delete(documentKey);
        }
        mirror(published);
        return published;
      } catch {
        const latest = sharedComposerDocument(destination);
        if (latest?.leaseClientId !== windowViewId()) break;
      }
    }
    if (pendingDraftTokens.get(documentKey) === token) {
      const latest = sharedComposerDocument(destination);
      if (latest?.leaseClientId !== windowViewId()) {
        pendingDrafts.delete(documentKey);
        pendingDraftTokens.delete(documentKey);
        if (latest) mirror(latest);
      }
    }
    return undefined;
  })();
  draftPublishes.set(documentKey, task);
  try {
    return await task;
  } finally {
    if (draftPublishes.get(documentKey) === task) {
      draftPublishes.delete(documentKey);
    }
  }
}

/**
 * Synchronously captures the immutable submitted origin before send while
 * immediately flushing any pending debounced draft so its resulting revision
 * is reflected even if the flush completes during send. Binds revision only
 * to the known pre-send document or this client's own acknowledged writes.
 */
export function captureSubmittedComposerOrigin(
  destination: ChatDestination,
): SubmittedComposerOrigin {
  const documentKey = key(destination);
  const origin: SubmittedComposerOrigin = {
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

  const submittedToken = pendingDraftTokens.get(documentKey);
  const pending = submittedToken !== undefined ? pendingDrafts.get(documentKey) : undefined;
  if (submittedToken !== undefined) {
    clearTimeout(draftPublishTimers.get(documentKey));
    draftPublishTimers.delete(documentKey);
  }
  const priorClaim = editorClaims.get(documentKey);
  const priorAttachmentDoc = attachmentWriteDocs.get(documentKey);
  const priorPublish = draftPublishes.get(documentKey);

  const noteOwnRevision = (doc: SharedComposerDocument | undefined) => {
    const ackRevision = acknowledgedComposerRevision(doc);
    if (ackRevision === undefined) return;
    if (origin.revision === undefined || ackRevision > origin.revision) {
      origin.revision = ackRevision;
    }
  };

  origin.ready = (async () => {
    const claimed = await priorClaim?.catch(() => undefined);
    noteOwnRevision(claimed);
    const attached = await priorAttachmentDoc?.catch(() => undefined);
    noteOwnRevision(attached);
    const publishedPrior = await priorPublish?.catch(() => undefined);
    noteOwnRevision(publishedPrior);
    if (
      submittedToken !== undefined &&
      pending !== undefined &&
      pendingDraftTokens.get(documentKey) === submittedToken
    ) {
      const published = await publishPendingDraft(destination, pending, submittedToken);
      noteOwnRevision(published);
    }
  })();

  return origin;
}

function cancelPendingDraft(destination: ChatDestination): void {
  const documentKey = key(destination);
  clearTimeout(draftPublishTimers.get(documentKey));
  draftPublishTimers.delete(documentKey);
  pendingDrafts.delete(documentKey);
  pendingDraftTokens.delete(documentKey);
}

/** Publishes pending keystrokes before a window releases its composer leases. */
export async function flushComposerDocumentsToDisk(): Promise<void> {
  // Capture local drafts immediately, including those still inside the debounce.
  await flushComposerDraftsToDisk();
  for (const [documentKey, draft] of [...pendingDrafts]) {
    const token = pendingDraftTokens.get(documentKey);
    if (token === undefined) continue;
    clearTimeout(draftPublishTimers.get(documentKey));
    draftPublishTimers.delete(documentKey);
    const separator = documentKey.indexOf("\0");
    const projectId = documentKey.slice(0, separator);
    const sessionId = documentKey.slice(separator + 1);
    await publishPendingDraft({ projectId, sessionId }, draft, token);
    if (pendingDraftTokens.get(documentKey) === token) {
      throw new Error("Could not preserve the latest chat draft.");
    }
  }
  await flushComposerDraftsToDisk();
}

/** Replaces draft text after an explicit chat action. */
export async function replaceComposerDocumentDraft(
  destination: ChatDestination,
  draft: string,
): Promise<void> {
  if (!inlineTextWithinLimit(draft, composerAttachmentCapabilities())) {
    throw new Error(INLINE_TEXT_TOO_LARGE_MESSAGE);
  }
  cancelPendingDraft(destination);
  const documentKey = key(destination);
  pendingDrafts.set(documentKey, draft);
  pendingDraftTokens.set(documentKey, nextDraftWriteToken++);
  localDraftChangeSeq.set(documentKey, (localDraftChangeSeq.get(documentKey) ?? 0) + 1);
  setComposerDraft(destination.sessionId, draft);
  for (let attempt = 0; attempt < 2; attempt += 1) {
    await acquireComposerDocumentLease(destination);
    try {
      mirror(await publishSharedComposerDraft(destination, draft));
      return;
    } catch {
      if (attempt === 1) {
        pendingDrafts.delete(documentKey);
        pendingDraftTokens.delete(documentKey);
        const latest = sharedComposerDocument(destination);
        if (latest) mirror(latest);
        throw new Error("Could not update that chat draft.");
      }
    }
  }
}

export async function removeComposerDocumentAttachment(
  destination: ChatDestination,
  attachmentId: string,
): Promise<void> {
  removePendingAttachment(destination.sessionId, attachmentId);
  const current = sharedComposerDocument(destination);
  if (!current) await ensureComposerDocument(destination);
  try {
    mirror(await removeSharedComposerAttachment(destination, attachmentId));
    await flushAppState();
  } catch {
    await ensureComposerDocument(destination);
  }
}

export async function clearComposerDocumentAttachments(
  destination: ChatDestination,
): Promise<void> {
  clearPendingAttachments(destination.sessionId);
  const current = sharedComposerDocument(destination);
  if (!current) await ensureComposerDocument(destination);
  try {
    mirror(await clearSharedComposerDocument(destination, false));
    await flushAppState();
  } catch {
    await ensureComposerDocument(destination);
  }
}

function matchesSubmittedOrigin(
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

export async function consumeComposerDocument(
  destination: ChatDestination,
  expected?: SubmittedComposerOrigin,
): Promise<boolean> {
  if (!expected) {
    cancelPendingDraft(destination);
    clearPendingAttachments(destination.sessionId);
    clearComposerDraft(destination.sessionId);
    await flushComposerDraftsToDisk();
    for (let attempt = 0; attempt < 2; attempt += 1) {
      if (!sharedComposerDocument(destination)) {
        await ensureComposerDocument(destination);
      }
      try {
        mirror(await clearSharedComposerDocument(destination, true));
        await flushAppState();
        return true;
      } catch {
        if (attempt === 1) {
          throw new Error(
            "Message sent, but its staged composer state could not be cleared.",
          );
        }
        await ensureComposerDocument(destination);
      }
    }
    return true;
  }

  await expected.ready;
  const expectedRevision = expected.revision;
  if (expectedRevision === undefined) return false;
  if (!matchesSubmittedOrigin(destination, expected)) return false;
  await flushComposerDraftsToDisk();
  if (!matchesSubmittedOrigin(destination, expected)) return false;

  for (let attempt = 0; attempt < 2; attempt += 1) {
    const current =
      sharedComposerDocument(destination) ??
      (await ensureComposerDocument(destination));
    if (
      current.revision !== expectedRevision ||
      !matchesSubmittedOrigin(destination, expected)
    ) {
      return false;
    }
    try {
      const documentKey = key(destination);
      const preClearDraftChangeSeq = localDraftChangeSeq.get(documentKey) ?? 0;
      const preClearDraftToken = pendingDraftTokens.get(documentKey);
      const preClearDraft = composerDraftForSession(destination.sessionId);
      const cleared = await clearSharedComposerDocument(
        destination,
        true,
        expectedRevision,
      );
      const clearAckRevision = acknowledgedComposerRevision(cleared);
      const latestShared = sharedComposerDocument(destination);
      const newerSharedArrived =
        latestShared !== undefined &&
        clearAckRevision !== undefined &&
        latestShared.revision > clearAckRevision;
      const currentDraft = composerDraftForSession(destination.sessionId);
      const localDraftUnchanged =
        !newerSharedArrived &&
        (localDraftChangeSeq.get(documentKey) ?? 0) === preClearDraftChangeSeq &&
        pendingDraftTokens.get(documentKey) === preClearDraftToken &&
        !pendingDrafts.has(documentKey) &&
        (currentDraft === preClearDraft || currentDraft === cleared.draft);
      const submittedSet = new Set(expected.attachmentIds);
      const currentPendingAttachments = pendingAttachmentsForSession(
        destination.sessionId,
      );
      const freshLocalAttachments = currentPendingAttachments.filter(
        (attachment) => !submittedSet.has(attachment.id),
      );
      const localAttachmentsUnchanged =
        !newerSharedArrived &&
        freshLocalAttachments.length === 0 &&
        currentPendingAttachments.length === expected.attachmentIds.length;

      if (localDraftUnchanged && localAttachmentsUnchanged) {
        cancelPendingDraft(destination);
        clearPendingAttachments(destination.sessionId);
        clearComposerDraft(destination.sessionId);
        mirror(cleared);
        await flushComposerDraftsToDisk();
        await flushAppState();
        return true;
      }

      // Preserve any fresh local edit, attachment, or newer shared revision
      // that landed while the clear response was returning.
      if (!newerSharedArrived) {
        if (localDraftUnchanged) {
          cancelPendingDraft(destination);
          clearComposerDraft(destination.sessionId);
          replaceComposerDraftFromShared(destination.sessionId, cleared.draft);
        }
        if (localAttachmentsUnchanged) {
          clearPendingAttachments(destination.sessionId);
        } else {
          replacePendingAttachmentsForSession(
            destination.sessionId,
            freshLocalAttachments,
          );
        }
        if (localDraftUnchanged) {
          await flushComposerDraftsToDisk();
        }
      }
      await flushAppState();
      return localDraftUnchanged;
    } catch (error) {
      if (isSharedComposerClearConflict(error)) {
        return false;
      }
      if (attempt === 1) {
        throw new Error(
          "Message sent, but its staged composer state could not be cleared.",
        );
      }
      const refreshed = await ensureComposerDocument(destination);
      // Never retarget a retry to a refreshed newer revision (lost-response or peer edit).
      if (refreshed.revision !== expectedRevision) {
        return false;
      }
    }
  }
  return false;
}

export function resetComposerDocumentStoreForTests(): void {
  for (const timer of draftPublishTimers.values()) clearTimeout(timer);
  draftPublishTimers.clear();
  pendingDrafts.clear();
  pendingDraftTokens.clear();
  localDraftChangeSeq.clear();
  draftPublishes.clear();
  attachmentWrites.clear();
  attachmentWriteDocs.clear();
  editorClaims.clear();
  stopMirror?.();
  stopMirror = undefined;
  resetSharedComposerDocumentsForTests();
}
