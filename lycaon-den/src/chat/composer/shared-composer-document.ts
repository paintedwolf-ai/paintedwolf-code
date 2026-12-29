/** Pending composer state shared by workspace views. */

import { createSignal } from "solid-js";
import { invoke } from "@tauri-apps/api/core";
import { sameComposerAttachment, type ComposerPendingAttachment } from "./composer-attachments.ts";
import { isTauriRuntime } from "../../platform/runtime.ts";
import { listenHostEvent } from "../../platform/windows/window-channel.ts";
import { windowViewId } from "../../platform/windows/window-subject.ts";
import { getAppStateSnapshot } from "../../store/app-state-snapshot.ts";
import { persistAppStateInBackground } from "../../store/app-state-background-write.ts";
import { parseComposerAttachmentDrafts } from "./composer-attachment-persistence.ts";

export type ChatDestination = {
  projectId: string;
  sessionId: string;
};

export type SharedComposerDocument = ChatDestination & {
  draft: string;
  attachments: ComposerPendingAttachment[];
  revision: number;
  leaseClientId?: string;
};

type ComposerDocumentSeed = ChatDestination & {
  draft: string;
  attachments: ComposerPendingAttachment[];
};

class SharedComposerClearConflictError extends Error {
  constructor() {
    super("shared composer document changed before this clear was applied");
    this.name = "SharedComposerClearConflictError";
  }
}

export function isSharedComposerClearConflict(error: unknown): boolean {
  return error instanceof SharedComposerClearConflictError;
}

let docsByKey: Record<string, SharedComposerDocument> = {};
const [docRevision, bumpDocRevision] = createSignal(0);

function setDocuments(
  update:
    | Record<string, SharedComposerDocument>
    | ((current: Record<string, SharedComposerDocument>) => Record<string, SharedComposerDocument>),
): void {
  const next = typeof update === "function" ? update(docsByKey) : update;
  if (next === docsByKey) return;
  docsByKey = next;
  bumpDocRevision((revision) => revision + 1);
}

const listeners = new Set<(document: SharedComposerDocument) => void>();
const localPreviewUrls = new Map<string, string>();
const acknowledgedRevisions = new WeakMap<SharedComposerDocument, number>();
const RETIRED_FLOOR_CAP = 256;
const retiredRevisionFloors = new Map<string, number>();
export type SharedComposerWriteToken = { readonly invalidated: boolean };
type ActiveWriteToken = { invalidated: boolean };
const activeWrites = new Map<string, Set<ActiveWriteToken>>();

export function beginSharedComposerWrite(
  destination: ChatDestination,
): SharedComposerWriteToken {
  return beginActiveWrite(key(destination));
}

export function endSharedComposerWrite(
  destination: ChatDestination,
  token: SharedComposerWriteToken,
): void {
  endActiveWrite(key(destination), token as ActiveWriteToken);
}
let listening = false;
let stopHostListening: (() => void) | undefined;
let hostListenGeneration = 0;
let nextLocalRevision = 1;

function withAcknowledgedRevision(
  selected: SharedComposerDocument,
  ackRevision: number,
): SharedComposerDocument {
  if (selected.revision === ackRevision) {
    acknowledgedRevisions.set(selected, ackRevision);
    return selected;
  }
  const copy = { ...selected };
  acknowledgedRevisions.set(copy, ackRevision);
  return copy;
}

export function acknowledgedComposerRevision(
  document: SharedComposerDocument | undefined,
): number | undefined {
  if (!document) return undefined;
  return acknowledgedRevisions.get(document) ?? document.revision;
}

function bumpLocalRevision(current?: number): number {
  nextLocalRevision = Math.max(nextLocalRevision, current ?? 0) + 1;
  return nextLocalRevision;
}

function recordRetiredFloor(docKey: string, revision: number): void {
  const prev = retiredRevisionFloors.get(docKey) ?? 0;
  retiredRevisionFloors.delete(docKey);
  retiredRevisionFloors.set(docKey, Math.max(prev, revision));
  if (retiredRevisionFloors.size > RETIRED_FLOOR_CAP) {
    const oldest = retiredRevisionFloors.keys().next().value;
    if (oldest !== undefined) retiredRevisionFloors.delete(oldest);
  }
}

function beginActiveWrite(docKey: string): ActiveWriteToken {
  const token: ActiveWriteToken = { invalidated: false };
  let tokens = activeWrites.get(docKey);
  if (!tokens) {
    tokens = new Set();
    activeWrites.set(docKey, tokens);
  }
  tokens.add(token);
  return token;
}

function endActiveWrite(docKey: string, token: ActiveWriteToken): void {
  const tokens = activeWrites.get(docKey);
  if (!tokens) return;
  tokens.delete(token);
  if (tokens.size === 0) activeWrites.delete(docKey);
}

function invalidateActiveWrites(docKey: string): void {
  const tokens = activeWrites.get(docKey);
  if (!tokens) return;
  for (const token of tokens) token.invalidated = true;
  activeWrites.delete(docKey);
}

function key(destination: ChatDestination): string {
  return `${destination.projectId}\0${destination.sessionId}`;
}

function previewUrlOf(
  attachment: ComposerPendingAttachment,
): string | undefined {
  return "previewUrl" in attachment ? attachment.previewUrl : undefined;
}

function previewKey(destination: ChatDestination, attachmentId: string): string {
  return `${key(destination)}\0${attachmentId}`;
}

function serializableAttachment(
  attachment: ComposerPendingAttachment,
): ComposerPendingAttachment {
  const serializable = { ...attachment };
  if ("previewUrl" in serializable) delete serializable.previewUrl;
  return serializable;
}

function restoreSeed(seed: ComposerDocumentSeed): ComposerDocumentSeed {
  const retained = parseComposerAttachmentDrafts(getAppStateSnapshot().composerAttachments)[seed.sessionId];
  return seed.attachments.length === 0 && retained?.projectId === seed.projectId
    ? { ...seed, attachments: retained.attachments }
    : seed;
}

function serializableSeed(seed: ComposerDocumentSeed): ComposerDocumentSeed {
  seed = restoreSeed(seed);
  return {
    ...seed,
    attachments: seed.attachments.map(serializableAttachment),
  };
}

function note(
  document: SharedComposerDocument,
  source: "local" | "bridge" = "local",
): SharedComposerDocument {
  const docKey = key(document);
  if (source === "bridge") {
    const floor = retiredRevisionFloors.get(docKey);
    if (floor !== undefined) {
      if (document.revision <= floor) return document;
      if (!document.draft && document.attachments.length === 0) {
        recordRetiredFloor(docKey, document.revision);
        return document;
      }
      retiredRevisionFloors.delete(docKey);
    }
  } else {
    retiredRevisionFloors.delete(docKey);
  }
  const previous = docsByKey[docKey];
  if (previous && previous.revision > document.revision) return previous;
  const previews = new Map(
    (previous?.attachments ?? []).flatMap((attachment) => {
      const previewUrl = previewUrlOf(attachment);
      return previewUrl ? [[attachment.id, previewUrl]] : [];
    }),
  );
  const localDocument = {
    ...document,
    attachments: document.attachments.map((attachment) => {
      const previewUrl = previewUrlOf(attachment);
      const preserved =
        previewUrl ??
        previews.get(attachment.id) ??
        localPreviewUrls.get(previewKey(document, attachment.id));
      return {
        ...attachment,
        ...(preserved ? { previewUrl: preserved } : {}),
      };
    }),
  };
  const present = new Set(
    localDocument.attachments.map((attachment) => attachment.id),
  );
  const prefix = `${key(document)}\0`;
  for (const localKey of localPreviewUrls.keys()) {
    const attachmentId = localKey.slice(prefix.length);
    if (localKey.startsWith(prefix) && !present.has(attachmentId)) {
      localPreviewUrls.delete(localKey);
    }
  }
  setDocuments((current) => ({
    ...current,
    [key(document)]: localDocument,
  }));
  const retained = parseComposerAttachmentDrafts(getAppStateSnapshot().composerAttachments);
  const before = JSON.stringify(retained);
  const updated = parseComposerAttachmentDrafts({ [document.sessionId]: document });
  delete retained[document.sessionId];
  const next = parseComposerAttachmentDrafts({ ...retained, ...updated });
  if (JSON.stringify(next) !== before) {
    void persistAppStateInBackground({ composerAttachments: Object.keys(next).length ? next : undefined });
  }
  for (const listener of listeners) listener(localDocument);
  return localDocument;
}

function localDocument(seed: ComposerDocumentSeed): SharedComposerDocument {
  return (
    docsByKey[key(seed)] ?? {
      ...restoreSeed(seed),
      revision: bumpLocalRevision(),
    }
  );
}

export function sharedComposerDocument(
  destination: ChatDestination,
): SharedComposerDocument | undefined {
  docRevision();
  return docsByKey[key(destination)];
}

/** Session IDs provably owned by `projectId` in shared composer memory or persisted attachment drafts. */
export function sharedComposerSessionIdsForProject(projectId: string): string[] {
  const targetProject = projectId.trim();
  if (!targetProject) return [];
  const ids = new Set<string>();
  for (const doc of Object.values(docsByKey)) {
    if (doc.projectId === targetProject && doc.sessionId.trim()) {
      ids.add(doc.sessionId.trim());
    }
  }
  const retained = parseComposerAttachmentDrafts(getAppStateSnapshot().composerAttachments);
  for (const [sessionId, entry] of Object.entries(retained)) {
    if (entry.projectId === targetProject && sessionId.trim()) {
      ids.add(sessionId.trim());
    }
  }
  return [...ids];
}

/** Removes a confirmed-deleted session's shared document, previews, and scoped persisted attachment metadata. */
export function retireSharedComposerDocument(destination: ChatDestination): void {
  const projectId = destination.projectId.trim();
  const sessionId = destination.sessionId.trim();
  if (!projectId || !sessionId) return;
  const normalized = { projectId, sessionId };
  const docKey = key(normalized);
  recordRetiredFloor(docKey, docsByKey[docKey]?.revision ?? 0);
  invalidateActiveWrites(docKey);
  const prefix = `${docKey}\0`;
  for (const localKey of localPreviewUrls.keys()) {
    if (localKey.startsWith(prefix)) localPreviewUrls.delete(localKey);
  }
  setDocuments((current) => {
    if (!(docKey in current)) return current;
    const next = { ...current };
    delete next[docKey];
    return next;
  });
  const retained = parseComposerAttachmentDrafts(getAppStateSnapshot().composerAttachments);
  const entry = retained[sessionId];
  if (entry && entry.projectId === projectId) {
    delete retained[sessionId];
    const next = parseComposerAttachmentDrafts(retained);
    void persistAppStateInBackground({
      composerAttachments: Object.keys(next).length ? next : undefined,
    });
  }
  if (isTauriRuntime()) {
    void invoke<SharedComposerDocument>("clear_shared_composer_document", {
      ...normalized,
      clearDraft: true,
    }).catch(() => undefined);
  }
}

export async function resolveSharedComposerDocument(
  seed: ComposerDocumentSeed,
): Promise<SharedComposerDocument> {
  if (!isTauriRuntime()) return note(localDocument(seed));
  const docKey = key(seed);
  const token = beginActiveWrite(docKey);
  try {
    const resolved = await invoke<SharedComposerDocument>("resolve_shared_composer_document", {
      seed: serializableSeed(seed),
    });
    return token.invalidated ? resolved : note(resolved);
  } finally {
    endActiveWrite(docKey, token);
  }
}

export async function acquireSharedComposerDocumentLease(
  seed: ComposerDocumentSeed,
): Promise<SharedComposerDocument> {
  if (!isTauriRuntime()) {
    const ack = {
      ...localDocument(seed),
      leaseClientId: windowViewId(),
    };
    return withAcknowledgedRevision(note(ack), ack.revision);
  }
  const docKey = key(seed);
  const token = beginActiveWrite(docKey);
  try {
    const ack = await invoke<SharedComposerDocument>(
      "acquire_shared_composer_document_lease",
      { seed: serializableSeed(seed), viewId: windowViewId() },
    );
    return token.invalidated ? ack : withAcknowledgedRevision(note(ack), ack.revision);
  } finally {
    endActiveWrite(docKey, token);
  }
}

export async function publishSharedComposerDraft(
  destination: ChatDestination,
  draft: string,
): Promise<SharedComposerDocument> {
  const current = sharedComposerDocument(destination);
  if (!current) {
    throw new Error("Shared composer document was not resolved.");
  }
  if (!isTauriRuntime()) {
    const ack = { ...current, draft, revision: bumpLocalRevision(current.revision) };
    return withAcknowledgedRevision(note(ack), ack.revision);
  }
  const docKey = key(destination);
  const token = beginActiveWrite(docKey);
  try {
    const ack = await invoke<SharedComposerDocument>(
      "update_shared_composer_document_draft",
      {
        ...destination,
        viewId: windowViewId(),
        revision: current.revision,
        draft,
      },
    );
    return token.invalidated ? ack : withAcknowledgedRevision(note(ack), ack.revision);
  } catch (error) {
    if (!token.invalidated) {
      await resolveSharedComposerDocument({
        ...destination,
        draft: current.draft,
        attachments: current.attachments,
      });
    }
    throw error;
  } finally {
    endActiveWrite(docKey, token);
  }
}

export async function applySharedComposerMutation(
  seed: ComposerDocumentSeed,
  attachments: ComposerPendingAttachment[],
  draftPrefill?: string,
  writeToken?: SharedComposerWriteToken,
): Promise<SharedComposerDocument> {
  const docKey = key(seed);
  if (!isTauriRuntime()) {
    const current = localDocument(seed);
    if (writeToken?.invalidated) return current;
    const merged = [...current.attachments];
    for (const attachment of attachments) {
      if (!merged.some((existing) => sameComposerAttachment(existing, attachment))) {
        merged.push(attachment);
      }
    }
    const ack = {
      ...current,
      attachments: merged,
      draft:
        current.draft.trim() || !draftPrefill ? current.draft : draftPrefill,
      revision: bumpLocalRevision(current.revision),
    };
    return withAcknowledgedRevision(note(ack), ack.revision);
  }
  const ownedToken = writeToken ? undefined : beginActiveWrite(docKey);
  const token = writeToken ?? ownedToken!;
  if (token.invalidated) {
    if (ownedToken) endActiveWrite(docKey, ownedToken);
    return localDocument(seed);
  }
  for (const attachment of attachments) {
    const previewUrl = previewUrlOf(attachment);
    if (previewUrl) {
      localPreviewUrls.set(previewKey(seed, attachment.id), previewUrl);
    }
  }
  const serializableAttachments = attachments.map(serializableAttachment);
  try {
    const ack = await invoke<SharedComposerDocument>(
      "apply_shared_composer_document_mutation",
      {
        seed: serializableSeed(seed),
        attachments: serializableAttachments,
        draftPrefill,
      },
    );
    return token.invalidated ? ack : withAcknowledgedRevision(note(ack), ack.revision);
  } catch (error) {
    for (const attachment of attachments) {
      localPreviewUrls.delete(previewKey(seed, attachment.id));
    }
    throw error;
  } finally {
    if (ownedToken) endActiveWrite(docKey, ownedToken);
  }
}

export async function protectSharedComposerSelection(
  destination: ChatDestination,
  draft: string,
  attachment: ComposerPendingAttachment,
): Promise<SharedComposerDocument> {
  const current = sharedComposerDocument(destination);
  if (!current) throw new Error("Shared composer document was not resolved.");
  if (attachment.kind !== "secret") {
    throw new Error("Protected composer updates require a secret attachment.");
  }
  if (!isTauriRuntime()) {
    const ack = {
      ...current,
      draft,
      attachments: current.attachments.some((item) => item.id === attachment.id)
        ? current.attachments
        : [...current.attachments, attachment],
      revision: bumpLocalRevision(current.revision),
    };
    return withAcknowledgedRevision(note(ack), ack.revision);
  }
  const docKey = key(destination);
  const token = beginActiveWrite(docKey);
  try {
    const ack = await invoke<SharedComposerDocument>(
      "protect_shared_composer_selection",
      {
        ...destination,
        viewId: windowViewId(),
        revision: current.revision,
        draft,
        attachment: serializableAttachment(attachment),
      },
    );
    return token.invalidated ? ack : withAcknowledgedRevision(note(ack), ack.revision);
  } finally {
    endActiveWrite(docKey, token);
  }
}

export async function removeSharedComposerAttachment(
  destination: ChatDestination,
  attachmentId: string,
): Promise<SharedComposerDocument> {
  localPreviewUrls.delete(previewKey(destination, attachmentId));
  const current = sharedComposerDocument(destination);
  if (!current) {
    throw new Error("Shared composer document was not resolved.");
  }
  if (!isTauriRuntime()) {
    const ack = {
      ...current,
      attachments: current.attachments.filter(
        (attachment) => attachment.id !== attachmentId,
      ),
      revision: bumpLocalRevision(current.revision),
    };
    return withAcknowledgedRevision(note(ack), ack.revision);
  }
  const docKey = key(destination);
  const token = beginActiveWrite(docKey);
  try {
    const ack = await invoke<SharedComposerDocument>(
      "remove_shared_composer_document_attachment",
      { ...destination, attachmentId },
    );
    return token.invalidated ? ack : withAcknowledgedRevision(note(ack), ack.revision);
  } finally {
    endActiveWrite(docKey, token);
  }
}

export async function clearSharedComposerDocument(
  destination: ChatDestination,
  clearDraft: boolean,
  expectedRevision?: number,
): Promise<SharedComposerDocument> {
  const current = sharedComposerDocument(destination);
  if (!current) {
    throw new Error("Shared composer document was not resolved.");
  }
  if (!isTauriRuntime()) {
    if (expectedRevision !== undefined && current.revision !== expectedRevision) {
      throw new SharedComposerClearConflictError();
    }
    const ack = {
      ...current,
      attachments: [],
      draft: clearDraft ? "" : current.draft,
      revision: bumpLocalRevision(current.revision),
    };
    return withAcknowledgedRevision(note(ack), ack.revision);
  }
  const docKey = key(destination);
  const token = beginActiveWrite(docKey);
  try {
    const outcome = await invoke<{
      cleared: boolean;
      document: SharedComposerDocument;
    }>("clear_shared_composer_document", {
      ...destination,
      clearDraft,
      ...(expectedRevision !== undefined ? { expectedRevision } : {}),
    });
    if (!outcome.cleared) {
      throw new SharedComposerClearConflictError();
    }
    return token.invalidated
      ? outcome.document
      : withAcknowledgedRevision(note(outcome.document), outcome.document.revision);
  } finally {
    endActiveWrite(docKey, token);
  }
}

export function subscribeSharedComposerDocuments(
  listener: (document: SharedComposerDocument) => void,
): () => void {
  listeners.add(listener);
  if (!listening && isTauriRuntime()) {
    listening = true;
    const generation = ++hostListenGeneration;
    void listenHostEvent<SharedComposerDocument>(
      "shared-composer-document-changed",
      ({ payload }) => note(payload, "bridge"),
    )
      .then((stop) => {
        if (generation !== hostListenGeneration || listeners.size === 0) {
          stop();
          listening = false;
          return;
        }
        stopHostListening = stop;
      })
      .catch((error) => {
        if (generation === hostListenGeneration) listening = false;
        console.debug("[shared-composer-document] subscription failed", error);
      });
  }
  return () => {
    listeners.delete(listener);
    if (listeners.size === 0) {
      hostListenGeneration += 1;
      stopHostListening?.();
      stopHostListening = undefined;
      listening = false;
    }
  };
}

export function resetSharedComposerDocumentsForTests(): void {
  setDocuments({});
  listeners.clear();
  localPreviewUrls.clear();
  retiredRevisionFloors.clear();
  activeWrites.clear();
  hostListenGeneration += 1;
  stopHostListening?.();
  stopHostListening = undefined;
  listening = false;
}
