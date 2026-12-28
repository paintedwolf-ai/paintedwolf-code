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
const RETIRED_FLOOR_CAP = 256;
const retiredRevisionFloors = new Map<string, number>();
const docWriteEpochs = new Map<string, number>();
let listening = false;
let stopHostListening: (() => void) | undefined;
let hostListenGeneration = 0;

function recordRetiredFloor(docKey: string, revision: number): void {
  const prev = retiredRevisionFloors.get(docKey) ?? 0;
  retiredRevisionFloors.delete(docKey);
  retiredRevisionFloors.set(docKey, Math.max(prev, revision));
  if (retiredRevisionFloors.size > RETIRED_FLOOR_CAP) {
    const oldest = retiredRevisionFloors.keys().next().value;
    if (oldest !== undefined) retiredRevisionFloors.delete(oldest);
  }
}

export function sharedComposerWriteEpoch(destination: ChatDestination): number {
  return docWriteEpochs.get(key(destination)) ?? 0;
}

function writeEpoch(docKey: string): number {
  return docWriteEpochs.get(docKey) ?? 0;
}

function isStaleWrite(docKey: string, epoch: number): boolean {
  return (docWriteEpochs.get(docKey) ?? 0) !== epoch;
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
      revision: 1,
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
  docWriteEpochs.set(docKey, (docWriteEpochs.get(docKey) ?? 0) + 1);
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
  const docKey = key(seed);
  const epoch = writeEpoch(docKey);
  if (!isTauriRuntime()) return note(localDocument(seed));
  const resolved = await invoke<SharedComposerDocument>("resolve_shared_composer_document", {
    seed: serializableSeed(seed),
  });
  return isStaleWrite(docKey, epoch) ? resolved : note(resolved);
}

export async function acquireSharedComposerDocumentLease(
  seed: ComposerDocumentSeed,
): Promise<SharedComposerDocument> {
  const docKey = key(seed);
  const epoch = writeEpoch(docKey);
  if (!isTauriRuntime()) {
    return note({
      ...localDocument(seed),
      leaseClientId: windowViewId(),
    });
  }
  const leased = await invoke<SharedComposerDocument>(
    "acquire_shared_composer_document_lease",
    { seed: serializableSeed(seed), viewId: windowViewId() },
  );
  return isStaleWrite(docKey, epoch) ? leased : note(leased);
}

export async function publishSharedComposerDraft(
  destination: ChatDestination,
  draft: string,
): Promise<SharedComposerDocument> {
  const docKey = key(destination);
  const epoch = writeEpoch(docKey);
  const current = sharedComposerDocument(destination);
  if (!current) {
    throw new Error("Shared composer document was not resolved.");
  }
  if (!isTauriRuntime()) {
    return note({ ...current, draft, revision: current.revision + 1 });
  }
  try {
    const published = await invoke<SharedComposerDocument>(
      "update_shared_composer_document_draft",
      {
        ...destination,
        viewId: windowViewId(),
        revision: current.revision,
        draft,
      },
    );
    return isStaleWrite(docKey, epoch) ? published : note(published);
  } catch (error) {
    if (!isStaleWrite(docKey, epoch)) {
      await resolveSharedComposerDocument({
        ...destination,
        draft: current.draft,
        attachments: current.attachments,
      });
    }
    throw error;
  }
}

export async function applySharedComposerMutation(
  seed: ComposerDocumentSeed,
  attachments: ComposerPendingAttachment[],
  draftPrefill?: string,
  expectedWriteEpoch?: number,
): Promise<SharedComposerDocument> {
  const docKey = key(seed);
  const epoch = expectedWriteEpoch ?? writeEpoch(docKey);
  if (!isTauriRuntime()) {
    const current = localDocument(seed);
    if (isStaleWrite(docKey, epoch)) return current;
    const merged = [...current.attachments];
    for (const attachment of attachments) {
      if (!merged.some((existing) => sameComposerAttachment(existing, attachment))) {
        merged.push(attachment);
      }
    }
    return note({
      ...current,
      attachments: merged,
      draft:
        current.draft.trim() || !draftPrefill ? current.draft : draftPrefill,
      revision: current.revision + 1,
    });
  }
  for (const attachment of attachments) {
    const previewUrl = previewUrlOf(attachment);
    if (previewUrl) {
      localPreviewUrls.set(previewKey(seed, attachment.id), previewUrl);
    }
  }
  const serializableAttachments = attachments.map(serializableAttachment);
  try {
    const mutated = await invoke<SharedComposerDocument>(
      "apply_shared_composer_document_mutation",
      {
        seed: serializableSeed(seed),
        attachments: serializableAttachments,
        draftPrefill,
      },
    );
    return isStaleWrite(docKey, epoch) ? mutated : note(mutated);
  } catch (error) {
    for (const attachment of attachments) {
      localPreviewUrls.delete(previewKey(seed, attachment.id));
    }
    throw error;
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
    return note({
      ...current,
      draft,
      attachments: current.attachments.some((item) => item.id === attachment.id)
        ? current.attachments
        : [...current.attachments, attachment],
      revision: current.revision + 1,
    });
  }
  return note(
    await invoke<SharedComposerDocument>("protect_shared_composer_selection", {
      ...destination,
      viewId: windowViewId(),
      revision: current.revision,
      draft,
      attachment: serializableAttachment(attachment),
    }),
  );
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
    return note({
      ...current,
      attachments: current.attachments.filter(
        (attachment) => attachment.id !== attachmentId,
      ),
      revision: current.revision + 1,
    });
  }
  return note(
    await invoke<SharedComposerDocument>(
      "remove_shared_composer_document_attachment",
      { ...destination, attachmentId },
    ),
  );
}

export async function clearSharedComposerDocument(
  destination: ChatDestination,
  clearDraft: boolean,
): Promise<SharedComposerDocument> {
  const prefix = `${key(destination)}\0`;
  for (const localKey of localPreviewUrls.keys()) {
    if (localKey.startsWith(prefix)) localPreviewUrls.delete(localKey);
  }
  const current = sharedComposerDocument(destination);
  if (!current) {
    throw new Error("Shared composer document was not resolved.");
  }
  if (!isTauriRuntime()) {
    return note({
      ...current,
      attachments: [],
      draft: clearDraft ? "" : current.draft,
      revision: current.revision + 1,
    });
  }
  return note(
    await invoke<SharedComposerDocument>("clear_shared_composer_document", {
      ...destination,
      clearDraft,
    }),
  );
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
  docWriteEpochs.clear();
  hostListenGeneration += 1;
  stopHostListening?.();
  stopHostListening = undefined;
  listening = false;
}
