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
  applySharedComposerMutation,
  acquireSharedComposerDocumentLease,
  beginSharedComposerWrite,
  clearSharedComposerDocument,
  endSharedComposerWrite,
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
} from "./shared-composer-document.ts";
import { windowViewId } from "../../platform/windows/window-subject.ts";
import { composerAttachmentCapabilities, isByteAttachment } from "./composer-attachments.ts";
import { INLINE_TEXT_TOO_LARGE_MESSAGE, inlineTextWithinLimit } from "./large-text-paste.ts";

type StageResult = { ok: true; draftPrefillApplied?: boolean } | { ok: false; reason: string };

const DRAFT_PUBLISH_DEBOUNCE_MS = 120;
const draftPublishTimers = new Map<string, ReturnType<typeof setTimeout>>();
const pendingDrafts = new Map<string, string>();
const pendingPrefillOwners = new Map<string, symbol>();
const editorClaims = new Map<string, Promise<SharedComposerDocument>>();
const attachmentWrites = new Map<string, Promise<StageResult>>();
const inFlightOps = new Map<string, number>();
const retirementEpochs = new Map<string, number>();
let stopMirror: (() => void) | undefined;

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
  const pendingDraft = pendingDrafts.get(documentKey);
  if (pendingDraft !== undefined) {
    if (
      (preservePendingDraft || document.leaseClientId === windowViewId()) &&
      document.draft !== pendingDraft
    ) {
      return;
    }
    pendingDrafts.delete(documentKey);
  }
  replaceComposerDraftFromShared(document.sessionId, document.draft);
  if (!keepPrefillOwner) invalidatePrefillOwner(document.sessionId);
}

function cancelPendingDraftsForSessions(sessionIds: readonly string[]): void {
  if (sessionIds.length === 0) return;
  const evicted = new Set(sessionIds);
  for (const sessionId of evicted) {
    pendingPrefillOwners.delete(sessionId);
  }
  for (const documentKey of [...pendingDrafts.keys()]) {
    const separator = documentKey.indexOf("\0");
    const sessionId = documentKey.slice(separator + 1);
    if (!evicted.has(sessionId)) continue;
    clearTimeout(draftPublishTimers.get(documentKey));
    draftPublishTimers.delete(documentKey);
    pendingDrafts.delete(documentKey);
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
  const prior = attachmentWrites.get(documentKey);
  const write = () => applyComposerMutation(normalized, attachments, draftPrefill);
  const settlement = prior ? prior.then(write, write) : write();
  attachmentWrites.set(documentKey, settlement);
  try {
    return await settlement;
  } finally {
    if (attachmentWrites.get(documentKey) === settlement) attachmentWrites.delete(documentKey);
  }
}

async function applyComposerMutation(
  destination: ChatDestination,
  attachments: ComposerPendingAttachment[],
  draftPrefill?: string,
): Promise<StageResult> {
  const { sessionId } = destination;
  const previousAttachments = pendingAttachmentsForSession(sessionId);
  const previousDraft = composerDraftForSession(sessionId);
  const result = addPendingAttachments(sessionId, attachments);
  if (!result.ok) return result;
  if (result.additions.length === 0 && !draftPrefill) return { ok: true };
  const wantsPrefill = Boolean(draftPrefill && !previousDraft.trim());
  const normalizedSessionId = sessionId.trim();
  const prefillOwner = wantsPrefill ? Symbol("prefill") : undefined;
  const ownsPrefill = () =>
    prefillOwner !== undefined && pendingPrefillOwners.get(normalizedSessionId) === prefillOwner;
  const documentKey = key(destination);
  const epoch = beginDocOp(documentKey);
  const sharedWrite = beginSharedComposerWrite(destination);
  const pendingClear = wantsPrefill && pendingDrafts.get(documentKey)?.trim() === "";

  try {
    if (wantsPrefill && draftPrefill && prefillOwner) {
      pendingPrefillOwners.set(normalizedSessionId, prefillOwner);
      if (pendingClear) {
        const clearDraft = pendingDrafts.get(documentKey) ?? "";
        cancelPendingDraft(destination);
        try {
          await publishSharedComposerDraft(destination, clearDraft);
        } catch {
          // Let applySharedComposerMutation observe the authoritative shared state.
        }
        if (retiredSince(documentKey, epoch)) {
          return { ok: false, reason: "Chat is no longer available." };
        }
      }
      if (ownsPrefill()) {
        setComposerDraft(sessionId, draftPrefill);
      }
    }

    let document: SharedComposerDocument;
    try {
      const prefillArg = ownsPrefill() ? draftPrefill : undefined;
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
        return { ok: false, reason: "Chat is no longer available." };
      }
      for (const addition of result.additions) {
        removePendingAttachment(sessionId, addition.id);
      }
      if (ownsPrefill() && composerDraftForSession(sessionId) === draftPrefill) {
        setComposerDraft(sessionId, previousDraft);
      }
      return { ok: false, reason: "Could not stage content in that chat." };
    }

    if (retiredSince(documentKey, epoch)) {
      return { ok: false, reason: "Chat is no longer available." };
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
      return { ok: false, reason: "Chat is no longer available." };
    }
    if (!draftPrefill) return { ok: true };
    const draftPrefillApplied =
      ownsPrefill() &&
      document.draft === draftPrefill &&
      composerDraftForSession(sessionId) === draftPrefill;
    return { ok: true, draftPrefillApplied };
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
  invalidatePrefillOwner(destination.sessionId);
  const documentKey = key(destination);
  pendingDrafts.set(documentKey, draft);
  clearTimeout(draftPublishTimers.get(documentKey));
  draftPublishTimers.set(
    documentKey,
    setTimeout(() => {
      draftPublishTimers.delete(documentKey);
      void publishPendingDraft(destination, draft);
    }, DRAFT_PUBLISH_DEBOUNCE_MS),
  );
  return true;
}

async function publishPendingDraft(
  destination: ChatDestination,
  draft: string,
): Promise<void> {
  const documentKey = key(destination);
  const epoch = beginDocOp(documentKey);
  try {
    await editorClaims.get(documentKey)?.catch(() => undefined);
    for (let attempt = 0; attempt < 2; attempt += 1) {
      if (retiredSince(documentKey, epoch)) return;
      if (pendingDrafts.get(documentKey) !== draft) return;
      try {
        const published = await publishSharedComposerDraft(destination, draft);
        if (retiredSince(documentKey, epoch)) return;
        mirror(published);
        return;
      } catch {
        if (retiredSince(documentKey, epoch)) return;
        const latest = sharedComposerDocument(destination);
        if (latest?.leaseClientId !== windowViewId()) break;
      }
    }
    if (!retiredSince(documentKey, epoch) && pendingDrafts.get(documentKey) === draft) {
      const latest = sharedComposerDocument(destination);
      if (latest?.leaseClientId !== windowViewId()) {
        pendingDrafts.delete(documentKey);
        if (latest) mirror(latest);
      }
    }
  } finally {
    endDocOp(documentKey);
  }
}

function cancelPendingDraft(destination: ChatDestination): void {
  const documentKey = key(destination);
  clearTimeout(draftPublishTimers.get(documentKey));
  draftPublishTimers.delete(documentKey);
  pendingDrafts.delete(documentKey);
}

/** Publishes pending keystrokes before a window releases its composer leases. */
export async function flushComposerDocumentsToDisk(): Promise<void> {
  // Capture local drafts immediately, including those still inside the debounce.
  await flushComposerDraftsToDisk();
  for (const [documentKey, draft] of [...pendingDrafts]) {
    clearTimeout(draftPublishTimers.get(documentKey));
    draftPublishTimers.delete(documentKey);
    const separator = documentKey.indexOf("\0");
    const projectId = documentKey.slice(0, separator);
    const sessionId = documentKey.slice(separator + 1);
    await publishPendingDraft({ projectId, sessionId }, draft);
    if (pendingDrafts.has(documentKey)) {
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
  const documentKey = key(destination);
  const epoch = beginDocOp(documentKey);
  cancelPendingDraft(destination);
  invalidatePrefillOwner(destination.sessionId);
  pendingDrafts.set(documentKey, draft);
  setComposerDraft(destination.sessionId, draft);
  invalidatePrefillOwner(destination.sessionId);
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
      mirror(updated);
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

export async function consumeComposerDocument(
  destination: ChatDestination,
): Promise<void> {
  const documentKey = key(destination);
  const epoch = beginDocOp(documentKey);
  try {
    cancelPendingDraft(destination);
    clearPendingAttachments(destination.sessionId);
    clearComposerDraft(destination.sessionId);
    invalidatePrefillOwner(destination.sessionId);
    await flushComposerDraftsToDisk();
    if (retiredSince(documentKey, epoch)) return;
    for (let attempt = 0; attempt < 2; attempt += 1) {
      if (!sharedComposerDocument(destination)) {
        await ensureComposerDocument(destination);
        if (retiredSince(documentKey, epoch)) return;
      }
      try {
        const cleared = await clearSharedComposerDocument(destination, true);
        if (retiredSince(documentKey, epoch)) return;
        mirror(cleared);
        await flushAppState();
        return;
      } catch {
        if (retiredSince(documentKey, epoch)) return;
        if (attempt === 1) {
          throw new Error("Message sent, but its staged composer state could not be cleared.");
        }
        await ensureComposerDocument(destination);
        if (retiredSince(documentKey, epoch)) return;
      }
    }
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
  attachmentWrites.clear();
  editorClaims.clear();
  inFlightOps.clear();
  retirementEpochs.clear();
  stopMirror?.();
  stopMirror = undefined;
  resetSharedComposerDocumentsForTests();
}
