/** Pending composer state shared by workspace views. */

import { createSignal, untrack } from "solid-js";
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

const [documents, setDocuments] = createSignal<
  Record<string, SharedComposerDocument>
>({});
const listeners = new Set<(document: SharedComposerDocument) => void>();
const localPreviewUrls = new Map<string, string>();
const acknowledgedRevisions = new WeakMap<SharedComposerDocument, number>();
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

function note(document: SharedComposerDocument): SharedComposerDocument {
  const previous = untrack(documents)[key(document)];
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
    untrack(documents)[key(seed)] ?? {
      ...restoreSeed(seed),
      revision: bumpLocalRevision(),
    }
  );
}

export function sharedComposerDocument(
  destination: ChatDestination,
): SharedComposerDocument | undefined {
  return documents()[key(destination)];
}

export async function resolveSharedComposerDocument(
  seed: ComposerDocumentSeed,
): Promise<SharedComposerDocument> {
  if (!isTauriRuntime()) return note(localDocument(seed));
  return note(
    await invoke<SharedComposerDocument>("resolve_shared_composer_document", {
      seed: serializableSeed(seed),
    }),
  );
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
  const ack = await invoke<SharedComposerDocument>(
    "acquire_shared_composer_document_lease",
    { seed: serializableSeed(seed), viewId: windowViewId() },
  );
  return withAcknowledgedRevision(note(ack), ack.revision);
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
    return withAcknowledgedRevision(note(ack), ack.revision);
  } catch (error) {
    await resolveSharedComposerDocument({
      ...destination,
      draft: current.draft,
      attachments: current.attachments,
    });
    throw error;
  }
}

export async function applySharedComposerMutation(
  seed: ComposerDocumentSeed,
  attachments: ComposerPendingAttachment[],
  draftPrefill?: string,
): Promise<SharedComposerDocument> {
  if (!isTauriRuntime()) {
    const current = localDocument(seed);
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
    return withAcknowledgedRevision(note(ack), ack.revision);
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
  return withAcknowledgedRevision(note(ack), ack.revision);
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
  const ack = await invoke<SharedComposerDocument>(
    "remove_shared_composer_document_attachment",
    { ...destination, attachmentId },
  );
  return withAcknowledgedRevision(note(ack), ack.revision);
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
  return withAcknowledgedRevision(note(outcome.document), outcome.document.revision);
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
      ({ payload }) => note(payload),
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
  hostListenGeneration += 1;
  stopHostListening?.();
  stopHostListening = undefined;
  listening = false;
}
