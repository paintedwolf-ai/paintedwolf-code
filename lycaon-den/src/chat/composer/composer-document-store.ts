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
  subscribeComposerDraftEvictions,
} from "./composer-drafts.ts";
import {
  acknowledgedComposerRevision,
  applySharedComposerMutation,
  acquireSharedComposerDocumentLease,
  beginSharedComposerWrite,
  clearSharedComposerDocument,
  endSharedComposerWrite,
  isSharedComposerClearConflict,
  publishSharedComposerDraft,
  protectSharedComposerSelection,
  removeSharedComposerAttachment,
  resolveSharedComposerDocument,
  resetSharedComposerDocumentsForTests,
  retireSharedComposerDocument,
  sharedComposerDocument,
  subscribeSharedComposerDocuments,
  type ChatDestination,
  type SharedComposerDocument,
  type SharedComposerWriteToken,
} from "./shared-composer-document.ts";
import { windowViewId } from "../../platform/windows/window-subject.ts";
import { composerAttachmentCapabilities, isByteAttachment } from "./composer-attachments.ts";
import { INLINE_TEXT_TOO_LARGE_MESSAGE, inlineTextWithinLimit } from "./large-text-paste.ts";

type StageResult = { ok: true; draftPrefillApplied?: boolean } | { ok: false; reason: string };

type PrefillOwner = {
  token: symbol;
  ownWriteDraft?: string;
};

const DRAFT_PUBLISH_DEBOUNCE_MS = 120;
const draftPublishTimers = new Map<string, ReturnType<typeof setTimeout>>();
const pendingDrafts = new Map<string, string>();
const pendingPrefillOwners = new Map<string, PrefillOwner>();
const pendingDraftTokens = new Map<string, number>();
const localDraftChangeSeq = new Map<string, number>();
const localAttachmentChangeSeq = new Map<string, number>();
let nextDraftWriteToken = 1;
const draftPublishes = new Map<string, Promise<SharedComposerDocument | undefined>>();
const editorClaims = new Map<string, Promise<SharedComposerDocument>>();
const attachmentWrites = new Map<string, Promise<StageResult>>();
const attachmentWriteDocs = new Map<string, Promise<SharedComposerDocument | undefined>>();
const inFlightOps = new Map<string, number>();
const retirementEpochs = new Map<string, number>();
const activeOwnMutationWrites = new Set<string>();
let stopMirror: (() => void) | undefined;

type SubmittedComposerOrigin = {
  destination: ChatDestination;
  revision: number | undefined;
  draft: string;
  attachmentIds: readonly string[];
  ready: Promise<void>;
  cancelled?: boolean;
};

/** Marks a submitted origin cancelled (e.g. on failed send restore) so late cleanup never removes restored content. */
export function cancelSubmittedComposerConsume(
  origin: SubmittedComposerOrigin | undefined,
): void {
  if (origin) origin.cancelled = true;
}

function beginDocOp(documentKey: string): number {
  inFlightOps.set(documentKey, (inFlightOps.get(documentKey) ?? 0) + 1);
  return retirementEpochs.get(documentKey) ?? 0;
}

function endDocOp(documentKey: string): void {
  const remaining = (inFlightOps.get(documentKey) ?? 1) - 1;
  if (remaining <= 0) {
    inFlightOps.delete(documentKey);
    retirementEpochs.delete(documentKey);
  } else {
    inFlightOps.set(documentKey, remaining);
  }
}

function retiredSince(documentKey: string, epoch: number): boolean {
  return (retirementEpochs.get(documentKey) ?? 0) !== epoch;
}

function invalidatePrefillOwner(sessionId: string): void {
  pendingPrefillOwners.delete(sessionId.trim());
}

function key(destination: ChatDestination): string {
  return `${destination.projectId}\0${destination.sessionId}`;
}

function mirror(
  document: SharedComposerDocument,
  preservePendingDraft = false,
  keepPrefillOwner = false,
): void {
  replacePendingAttachmentsForSession(
    document.sessionId,
    document.attachments,
  );
  const documentKey = key(document);
  const ownMutationInFlight = activeOwnMutationWrites.has(documentKey);
  const pendingDraft = pendingDrafts.get(documentKey);
  if (pendingDraft !== undefined) {
    if (
      (preservePendingDraft || ownMutationInFlight || document.leaseClientId === windowViewId()) &&
      document.draft !== pendingDraft
    ) {
      return;
    }
    pendingDrafts.delete(documentKey);
    pendingDraftTokens.delete(documentKey);
  }
  replaceComposerDraftFromShared(document.sessionId, document.draft);
  if (!keepPrefillOwner) {
    const owner = pendingPrefillOwners.get(document.sessionId.trim());
    if (!owner || owner.ownWriteDraft !== document.draft) {
      invalidatePrefillOwner(document.sessionId);
    }
  }
}

function cancelPendingDraftsForSessions(sessionIds: readonly string[]): void {
  if (sessionIds.length === 0) return;
  const evicted = new Set(sessionIds);
  for (const sessionId of evicted) {
    pendingPrefillOwners.delete(sessionId);
  }
  const keys = new Set([...pendingDrafts.keys(), ...pendingDraftTokens.keys()]);
  for (const documentKey of keys) {
    const separator = documentKey.indexOf("\0");
    const sessionId = documentKey.slice(separator + 1);
    if (!evicted.has(sessionId)) continue;
    clearTimeout(draftPublishTimers.get(documentKey));
    draftPublishTimers.delete(documentKey);
    pendingDrafts.delete(documentKey);
    pendingDraftTokens.delete(documentKey);
  }
}

subscribeComposerDraftEvictions(cancelPendingDraftsForSessions);

export function startComposerDocumentMirror(): () => void {
  stopMirror?.();
  const unsubscribe = subscribeSharedComposerDocuments(mirror);
  let stopped = false;
  const stop = () => {
    if (stopped) return;
    stopped = true;
    unsubscribe();
    if (stopMirror === stop) {
      stopMirror = undefined;
      for (const timer of draftPublishTimers.values()) clearTimeout(timer);
      draftPublishTimers.clear();
      pendingDrafts.clear();
      pendingDraftTokens.clear();
    }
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
  const documentKey = key(destination);
  const epoch = beginDocOp(documentKey);
  try {
    const document = await resolveSharedComposerDocument(seed(destination));
    if (retiredSince(documentKey, epoch)) return document;
    mirror(document, true);
    return document;
  } finally {
    endDocOp(documentKey);
  }
}

export async function acquireComposerDocumentLease(
  destination: ChatDestination,
): Promise<SharedComposerDocument> {
  const documentKey = key(destination);
  const epoch = beginDocOp(documentKey);
  const claim = acquireSharedComposerDocumentLease(seed(destination));
  editorClaims.set(documentKey, claim);
  try {
    const document = await claim;
    if (retiredSince(documentKey, epoch)) return document;
    mirror(document);
    return document;
  } finally {
    if (editorClaims.get(documentKey) === claim) {
      editorClaims.delete(documentKey);
    }
    endDocOp(documentKey);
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
  const epoch = beginDocOp(documentKey);
  const sharedWrite = beginSharedComposerWrite(normalized);
  const prior = attachmentWrites.get(documentKey);
  const write = () =>
    applyComposerMutation(normalized, attachments, draftPrefill, epoch, sharedWrite);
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
  draftPrefill: string | undefined,
  epoch: number,
  sharedWrite: SharedComposerWriteToken,
): Promise<{ result: StageResult; document?: SharedComposerDocument }> {
  const { sessionId } = destination;
  const normalizedSessionId = sessionId.trim();
  const documentKey = key(destination);
  let prefillOwner: PrefillOwner | undefined;
  const ownsPrefill = () =>
    prefillOwner !== undefined &&
    pendingPrefillOwners.get(normalizedSessionId)?.token === prefillOwner.token;

  try {
    if (retiredSince(documentKey, epoch) || sharedWrite.invalidated) {
      return { result: { ok: false, reason: "Chat is no longer available." } };
    }
    const previousAttachments = pendingAttachmentsForSession(sessionId);
    const previousDraft = composerDraftForSession(sessionId);
    const result = addPendingAttachments(sessionId, attachments);
    if (!result.ok) return { result };
    if (result.additions.length === 0 && !draftPrefill) return { result: { ok: true } };
    if (result.additions.length > 0) {
      localAttachmentChangeSeq.set(
        documentKey,
        (localAttachmentChangeSeq.get(documentKey) ?? 0) + 1,
      );
    }
    const wantsPrefill = Boolean(draftPrefill && !previousDraft.trim());
    prefillOwner = wantsPrefill ? { token: Symbol("prefill") } : undefined;
    const pendingClear = wantsPrefill && pendingDrafts.get(documentKey)?.trim() === "";

    if (wantsPrefill && draftPrefill && prefillOwner) {
      pendingPrefillOwners.set(normalizedSessionId, prefillOwner);
      if (pendingClear) {
        const clearDraft = pendingDrafts.get(documentKey) ?? "";
        cancelPendingDraft(destination);
        prefillOwner.ownWriteDraft = clearDraft;
        try {
          await publishSharedComposerDraft(destination, clearDraft);
        } catch {
          // Let applySharedComposerMutation observe the authoritative shared state.
        } finally {
          prefillOwner.ownWriteDraft = undefined;
        }
        if (retiredSince(documentKey, epoch)) {
          return { result: { ok: false, reason: "Chat is no longer available." } };
        }
      }
      if (ownsPrefill()) {
        setComposerDraft(sessionId, draftPrefill);
      }
    }

    let document: SharedComposerDocument;
    activeOwnMutationWrites.add(documentKey);
    try {
      const prefillArg = ownsPrefill() ? draftPrefill : undefined;
      if (prefillOwner && prefillArg !== undefined) {
        prefillOwner.ownWriteDraft = prefillArg;
      }
      document = await applySharedComposerMutation(
        {
          ...destination,
          draft: previousDraft,
          attachments: previousAttachments,
        },
        result.additions,
        prefillArg,
        sharedWrite,
      );
    } catch {
      if (retiredSince(documentKey, epoch)) {
        return { result: { ok: false, reason: "Chat is no longer available." } };
      }
      for (const addition of result.additions) {
        removePendingAttachment(sessionId, addition.id);
      }
      if (ownsPrefill() && composerDraftForSession(sessionId) === draftPrefill) {
        setComposerDraft(sessionId, previousDraft);
      }
      return { result: { ok: false, reason: "Could not stage content in that chat." } };
    } finally {
      activeOwnMutationWrites.delete(documentKey);
      if (prefillOwner) prefillOwner.ownWriteDraft = undefined;
    }

    if (retiredSince(documentKey, epoch)) {
      return { result: { ok: false, reason: "Chat is no longer available." } };
    }

    // Preserve local text until its debounced publish; persistence failure after commit does not roll back.
    if (prefillOwner !== undefined && !ownsPrefill()) {
      // A newer user edit took ownership while staging was in flight; never overwrite it.
      replacePendingAttachmentsForSession(document.sessionId, document.attachments);
    } else {
      mirror(document, true, ownsPrefill());
    }
    try {
      await flushAppState();
    } catch {
      // Committed shared state stays mirrored locally for subsequent persistence.
    }
    if (retiredSince(documentKey, epoch)) {
      return { result: { ok: false, reason: "Chat is no longer available." } };
    }
    if (!draftPrefill) return { result: { ok: true }, document };
    const draftPrefillApplied =
      ownsPrefill() &&
      document.draft === draftPrefill &&
      composerDraftForSession(sessionId) === draftPrefill;
    return { result: { ok: true, draftPrefillApplied }, document };
  } finally {
    if (ownsPrefill()) {
      pendingPrefillOwners.delete(normalizedSessionId);
    }
    endSharedComposerWrite(destination, sharedWrite);
    endDocOp(documentKey);
  }
}

export async function protectComposerSelection(
  destination: ChatDestination,
  original: { draft: string; sharedDraft?: string },
  draft: string,
  attachment: ComposerPendingAttachment,
): Promise<void> {
  const documentKey = key(destination);
  const epoch = beginDocOp(documentKey);
  try {
    const checkDraft = () => {
      if (composerDraftForSession(destination.sessionId) !== original.draft) {
        throw new Error("The selected draft changed. Select it again.");
      }
    };
    checkDraft();
    const leased = await acquireComposerDocumentLease(destination);
    if (retiredSince(documentKey, epoch)) {
      throw new Error("Chat is no longer available.");
    }
    checkDraft();
    if (leased.draft !== original.draft && leased.draft !== original.sharedDraft) {
      cancelPendingDraft(destination);
      mirror(leased);
      throw new Error("The selected draft changed. Select it again.");
    }
    cancelPendingDraft(destination);
    const document = await protectSharedComposerSelection(destination, draft, attachment);
    if (retiredSince(documentKey, epoch)) {
      throw new Error("Chat is no longer available.");
    }
    mirror(document);
    await flushComposerDraftsToDisk();
    if (retiredSince(documentKey, epoch)) {
      throw new Error("Chat is no longer available.");
    }
  } finally {
    endDocOp(documentKey);
  }
}

/** Updates the local mirror before publishing the draft. */
export function updateComposerDocumentDraft(
  destination: ChatDestination,
  draft: string,
): boolean {
  if (!inlineTextWithinLimit(draft, composerAttachmentCapabilities())) return false;
  setComposerDraft(destination.sessionId, draft);
  invalidatePrefillOwner(destination.sessionId);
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
  const epoch = beginDocOp(documentKey);
  const task = (async (): Promise<SharedComposerDocument | undefined> => {
    try {
      await editorClaims.get(documentKey)?.catch(() => undefined);
      for (let attempt = 0; attempt < 2; attempt += 1) {
        if (retiredSince(documentKey, epoch)) return undefined;
        if (pendingDraftTokens.get(documentKey) !== token) return undefined;
        try {
          const published = await publishSharedComposerDraft(destination, draft);
          if (retiredSince(documentKey, epoch)) return undefined;
          if (pendingDraftTokens.get(documentKey) === token) {
            pendingDraftTokens.delete(documentKey);
          }
          mirror(published);
          return published;
        } catch {
          if (retiredSince(documentKey, epoch)) return undefined;
          const latest = sharedComposerDocument(destination);
          if (latest?.leaseClientId !== windowViewId()) break;
        }
      }
      if (!retiredSince(documentKey, epoch) && pendingDraftTokens.get(documentKey) === token) {
        const latest = sharedComposerDocument(destination);
        if (latest?.leaseClientId !== windowViewId()) {
          pendingDrafts.delete(documentKey);
          pendingDraftTokens.delete(documentKey);
          if (latest) mirror(latest);
        }
      }
      return undefined;
    } finally {
      endDocOp(documentKey);
    }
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
  while (pendingDrafts.size > 0) {
    const keys = [...pendingDrafts.keys()];
    let progressed = false;
    for (const documentKey of keys) {
      const draft = pendingDrafts.get(documentKey);
      const token = pendingDraftTokens.get(documentKey);
      if (draft === undefined || token === undefined) continue;
      progressed = true;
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
    if (!progressed) break;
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
  const documentKey = key(destination);
  const epoch = beginDocOp(documentKey);
  cancelPendingDraft(destination);
  invalidatePrefillOwner(destination.sessionId);
  pendingDrafts.set(documentKey, draft);
  pendingDraftTokens.set(documentKey, nextDraftWriteToken++);
  localDraftChangeSeq.set(documentKey, (localDraftChangeSeq.get(documentKey) ?? 0) + 1);
  setComposerDraft(destination.sessionId, draft);
  try {
    for (let attempt = 0; attempt < 2; attempt += 1) {
      await acquireComposerDocumentLease(destination);
      if (retiredSince(documentKey, epoch)) return;
      try {
        const published = await publishSharedComposerDraft(destination, draft);
        if (retiredSince(documentKey, epoch)) return;
        mirror(published);
        return;
      } catch {
        if (retiredSince(documentKey, epoch)) return;
        if (attempt === 1) {
          pendingDrafts.delete(documentKey);
          pendingDraftTokens.delete(documentKey);
          const latest = sharedComposerDocument(destination);
          if (latest) mirror(latest);
          throw new Error("Could not update that chat draft.");
        }
      }
    }
  } finally {
    endDocOp(documentKey);
  }
}

export async function removeComposerDocumentAttachment(
  destination: ChatDestination,
  attachmentId: string,
): Promise<void> {
  const documentKey = key(destination);
  const epoch = beginDocOp(documentKey);
  try {
    removePendingAttachment(destination.sessionId, attachmentId);
    const current = sharedComposerDocument(destination);
    if (!current) await ensureComposerDocument(destination);
    if (retiredSince(documentKey, epoch)) return;
    try {
      const updated = await removeSharedComposerAttachment(destination, attachmentId);
      if (retiredSince(documentKey, epoch)) return;
      // Preserve local text until its debounced publish.
      mirror(updated, true);
      await flushAppState();
    } catch {
      if (retiredSince(documentKey, epoch)) return;
      await ensureComposerDocument(destination);
    }
  } finally {
    endDocOp(documentKey);
  }
}

export async function clearComposerDocumentAttachments(
  destination: ChatDestination,
): Promise<void> {
  const documentKey = key(destination);
  const epoch = beginDocOp(documentKey);
  try {
    clearPendingAttachments(destination.sessionId);
    const current = sharedComposerDocument(destination);
    if (!current) await ensureComposerDocument(destination);
    if (retiredSince(documentKey, epoch)) return;
    try {
      const cleared = await clearSharedComposerDocument(destination, false);
      if (retiredSince(documentKey, epoch)) return;
      mirror(cleared);
      await flushAppState();
    } catch {
      if (retiredSince(documentKey, epoch)) return;
      await ensureComposerDocument(destination);
    }
  } finally {
    endDocOp(documentKey);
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
  options?: { eagerLocalClear?: boolean },
): Promise<boolean> {
  const documentKey = key(destination);
  const epoch = beginDocOp(documentKey);
  try {
    if (!expected) {
      cancelPendingDraft(destination);
      clearPendingAttachments(destination.sessionId);
      clearComposerDraft(destination.sessionId);
      invalidatePrefillOwner(destination.sessionId);
      await flushComposerDraftsToDisk();
      if (retiredSince(documentKey, epoch)) return false;
      for (let attempt = 0; attempt < 2; attempt += 1) {
        if (!sharedComposerDocument(destination)) {
          await ensureComposerDocument(destination);
          if (retiredSince(documentKey, epoch)) return false;
        }
        try {
          const cleared = await clearSharedComposerDocument(destination, true);
          if (retiredSince(documentKey, epoch)) return false;
          mirror(cleared);
          await flushAppState();
          return true;
        } catch {
          if (retiredSince(documentKey, epoch)) return false;
          if (attempt === 1) {
            throw new Error(
              "Message sent, but its staged composer state could not be cleared.",
            );
          }
          await ensureComposerDocument(destination);
          if (retiredSince(documentKey, epoch)) return false;
        }
      }
      return true;
    }

    const eagerLocalClear = Boolean(options?.eagerLocalClear);
    const preEagerChangeSeq = localDraftChangeSeq.get(documentKey) ?? 0;
    const preEagerAttachmentSeq = localAttachmentChangeSeq.get(documentKey) ?? 0;
    const removeSubmittedAttachmentsIfMovedByThisWindow = async (
      doc: SharedComposerDocument | undefined,
    ): Promise<void> => {
      if (!eagerLocalClear || expected.cancelled) return;
      const localMoved =
        (localDraftChangeSeq.get(documentKey) ?? 0) !== preEagerChangeSeq ||
        (localAttachmentChangeSeq.get(documentKey) ?? 0) !== preEagerAttachmentSeq;
      if (!localMoved || !doc || doc.leaseClientId !== windowViewId()) return;
      if (
        expected.draft &&
        (localDraftChangeSeq.get(documentKey) ?? 0) === preEagerChangeSeq &&
        doc.draft === expected.draft
      ) {
        await publishSharedComposerDraft(destination, "");
        if (retiredSince(documentKey, epoch) || expected.cancelled) return;
      }
      for (const attachmentId of expected.attachmentIds) {
        if (retiredSince(documentKey, epoch) || expected.cancelled) return;
        const latest = sharedComposerDocument(destination);
        if (!latest || latest.leaseClientId !== windowViewId()) return;
        if (!latest.attachments.some((attachment) => attachment.id === attachmentId)) {
          continue;
        }
        await removeComposerDocumentAttachment(destination, attachmentId);
      }
    };
    if (eagerLocalClear) {
      cancelPendingDraft(destination);
      clearPendingAttachments(destination.sessionId);
      clearComposerDraft(destination.sessionId);
      invalidatePrefillOwner(destination.sessionId);
    }

    await expected.ready;
    if (retiredSince(documentKey, epoch) || expected.cancelled) return false;
    const expectedRevision = expected.revision;
    if (expectedRevision === undefined) {
      if (eagerLocalClear) {
        await flushComposerDraftsToDisk();
      }
      return false;
    }
    if (!eagerLocalClear && !matchesSubmittedOrigin(destination, expected)) return false;
    if (eagerLocalClear) {
      const currentDoc = sharedComposerDocument(destination);
      if (currentDoc && currentDoc.revision !== expectedRevision) {
        await removeSubmittedAttachmentsIfMovedByThisWindow(currentDoc);
        return false;
      }
    }
    await flushComposerDraftsToDisk();
    if (retiredSince(documentKey, epoch) || expected.cancelled) return false;
    if (!eagerLocalClear && !matchesSubmittedOrigin(destination, expected)) return false;
    if (eagerLocalClear) {
      const currentDoc = sharedComposerDocument(destination);
      if (currentDoc && currentDoc.revision !== expectedRevision) {
        await removeSubmittedAttachmentsIfMovedByThisWindow(currentDoc);
        return false;
      }
    }

    for (let attempt = 0; attempt < 2; attempt += 1) {
      const current =
        sharedComposerDocument(destination) ??
        (await ensureComposerDocument(destination));
      if (retiredSince(documentKey, epoch)) return false;
      if (
        current.revision !== expectedRevision ||
        (!eagerLocalClear && !matchesSubmittedOrigin(destination, expected))
      ) {
        if (current.revision !== expectedRevision) {
          await removeSubmittedAttachmentsIfMovedByThisWindow(current);
        }
        return false;
      }
      try {
        const preClearDraftChangeSeq = eagerLocalClear
          ? preEagerChangeSeq
          : (localDraftChangeSeq.get(documentKey) ?? 0);
        const preClearDraftToken = eagerLocalClear
          ? undefined
          : pendingDraftTokens.get(documentKey);
        const preClearDraft = eagerLocalClear
          ? ""
          : composerDraftForSession(destination.sessionId);
        const cleared = await clearSharedComposerDocument(
          destination,
          true,
          expectedRevision,
        );
        if (retiredSince(documentKey, epoch)) return false;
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
        const expectedAttachmentCount = eagerLocalClear
          ? 0
          : expected.attachmentIds.length;
        const localAttachmentsUnchanged =
          !newerSharedArrived &&
          freshLocalAttachments.length === 0 &&
          currentPendingAttachments.length === expectedAttachmentCount;

        if (localDraftUnchanged && localAttachmentsUnchanged) {
          cancelPendingDraft(destination);
          clearPendingAttachments(destination.sessionId);
          clearComposerDraft(destination.sessionId);
          invalidatePrefillOwner(destination.sessionId);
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
            invalidatePrefillOwner(destination.sessionId);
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
        if (retiredSince(documentKey, epoch)) return false;
        if (isSharedComposerClearConflict(error)) {
          await removeSubmittedAttachmentsIfMovedByThisWindow(
            sharedComposerDocument(destination),
          );
          return false;
        }
        if (attempt === 1) {
          throw new Error(
            "Message sent, but its staged composer state could not be cleared.",
          );
        }
        const refreshed = await ensureComposerDocument(destination);
        if (retiredSince(documentKey, epoch)) return false;
        // Never retarget a retry to a refreshed newer revision (lost-response or peer edit).
        if (refreshed.revision !== expectedRevision) {
          await removeSubmittedAttachmentsIfMovedByThisWindow(refreshed);
          return false;
        }
      }
    }
    return false;
  } finally {
    endDocOp(documentKey);
  }
}

/** Retires a confirmed-deleted session's composer draft, pending attachments, timers, and shared document. */
export function retireComposerDocumentForSession(destination: ChatDestination): void {
  const projectId = destination.projectId.trim();
  const sessionId = destination.sessionId.trim();
  if (!projectId || !sessionId) return;
  const normalized = { projectId, sessionId };
  const documentKey = key(normalized);
  if ((inFlightOps.get(documentKey) ?? 0) > 0) {
    retirementEpochs.set(documentKey, (retirementEpochs.get(documentKey) ?? 0) + 1);
  }
  cancelPendingDraft(normalized);
  invalidatePrefillOwner(sessionId);
  editorClaims.delete(documentKey);
  clearPendingAttachments(sessionId);
  clearComposerDraft(sessionId);
  retireSharedComposerDocument(normalized);
}

export function resetComposerDocumentStoreForTests(): void {
  for (const timer of draftPublishTimers.values()) clearTimeout(timer);
  draftPublishTimers.clear();
  pendingDrafts.clear();
  pendingPrefillOwners.clear();
  pendingDraftTokens.clear();
  localDraftChangeSeq.clear();
  localAttachmentChangeSeq.clear();
  draftPublishes.clear();
  attachmentWrites.clear();
  attachmentWriteDocs.clear();
  editorClaims.clear();
  inFlightOps.clear();
  retirementEpochs.clear();
  activeOwnMutationWrites.clear();
  stopMirror?.();
  stopMirror = undefined;
  resetSharedComposerDocumentsForTests();
}
