import { applyPatch, reversePatch, structuredPatch } from "diff";
import * as Y from "yjs";
import type { LycaonClient } from "../../api/client.ts";
import { isApiErrorCode, type CheckoutWriteTarget } from "../../api/http.ts";
import type { EditorDocument } from "../../api/types.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { clientIdentity } from "../../platform/connection/client-identity.ts";
import { worktreeIdFromBranchId } from "../source/files-checkout-scope.ts";
import { editorDocumentAddress } from "../source/outside-namespace.ts";
import { decodeUpdate, type OutboxRecord, type ReplicaCheckpoint } from "./document-outbox.ts";
import { decodeDocumentState, type DocumentReplica } from "./document-replica.ts";
import { refreshFileDocumentRetention } from "./files-document-metadata.ts";

/** The documents that this window holds open. */
export type OpenDocuments = {
  replica: (documentId: string) => DocumentReplica | undefined;
  /** The open document that has the file's project, checkout and path. */
  at: (file: EditorDocument) => DocumentReplica | undefined;
};

const NO_EDITABLE_FILE = [
  API_ERROR_CODE.EDITOR_DOCUMENT_NOT_FOUND, API_ERROR_CODE.SOURCE_NOT_FOUND, API_ERROR_CODE.SOURCE_PATH_DENIED,
  API_ERROR_CODE.SOURCE_BINARY, API_ERROR_CODE.SOURCE_CONTENT_TOO_LARGE,
];

/** What a person typed into a document that the host no longer has. */
type EndedEdit = {
  operationId: string;
  sessionId: string;
  file: EditorDocument;
  base: string;
  typed: string;
};

/** Work that the host has not confirmed. */
export function isPendingRecord(record: OutboxRecord): boolean {
  return record.kind === "format" || (record.kind === "update" && !record.acknowledged) || (record.kind === "command" && !record.result);
}

function textOf(updates: string[]): string {
  const doc = new Y.Doc();
  for (const update of updates) Y.applyUpdate(doc, decodeUpdate(update));
  const text = doc.getText("text").toString();
  doc.destroy();
  return text;
}

/** One edit for each history of the document; undefined where a history has no stored text to build on. */
function endedEdits(records: OutboxRecord[]): EndedEdit[] | undefined {
  const checkpoints = records.flatMap((record): ReplicaCheckpoint[] => record.kind === "checkpoint" ? [record]
    : record.kind === "command" && record.historyBase ? [record.historyBase] : []);
  const updates = records.filter(record => record.kind === "update").sort((a, b) => a.sequence - b.sequence);
  const edits: EndedEdit[] = [];
  for (const epoch of new Set(updates.filter(isPendingRecord).map(record => record.epoch))) {
    const stored = checkpoints.filter(checkpoint => checkpoint.epoch === epoch);
    const typed = updates.filter(record => record.epoch === epoch);
    const latest = stored.reduce<ReplicaCheckpoint | undefined>((newest, checkpoint) =>
      newest && newest.confirmed.revision >= checkpoint.confirmed.revision ? newest : checkpoint, undefined);
    const first = typed.find(isPendingRecord);
    if (!latest || !first) return undefined;
    const confirmed = [...stored.map(checkpoint => checkpoint.confirmed.crdt_update),
      ...typed.filter(record => record.acknowledged).map(record => record.update)];
    edits.push({
      operationId: first.operationId, sessionId: first.sessionId, file: latest.confirmed, base: textOf(confirmed),
      typed: textOf([...confirmed, ...stored.map(checkpoint => checkpoint.state), ...typed.map(record => record.update)]),
    });
  }
  return edits;
}

/** The edit applied to another text, which may hold it already, or undefined where the lines around it differ. */
function fitted(edit: EndedEdit, text: string): string | undefined {
  if (text === edit.base) return edit.typed;
  const patch = structuredPatch("", "", edit.base, edit.typed, undefined, undefined, { context: 3, maxEditLength: 2000 });
  if (!patch || patch.hunks.some(hunk => hunk.oldLines === 0)) return undefined;
  const result = applyPatch(text, patch);
  if (result !== false) return result;
  return applyPatch(text, reversePatch(patch)) === false ? undefined : text;
}

/**
 * The document that now stands on the edit's path, or undefined while no editable file is there.
 * The host opens a file outside the project only by its own identity, which an open tab knows.
 */
async function openSuccessor(client: LycaonClient, projectId: string, file: EditorDocument, tab: DocumentReplica | undefined): Promise<EditorDocument | undefined> {
  const worktreeId = worktreeIdFromBranchId(file.branch_id);
  const target: CheckoutWriteTarget = worktreeId ? { worktreeId } : { checkoutTarget: "project" };
  const address = editorDocumentAddress(projectId, { rootId: file.root_id, path: file.path, fileId: tab?.accepted.file_id ?? file.file_id });
  try {
    return await client.openEditorDocument(projectId, { ...address, client_id: clientIdentity() }, undefined, target);
  } catch (error) {
    if (isApiErrorCode(error, NO_EDITABLE_FILE)) return undefined;
    throw error;
  }
}

async function deliver(client: LycaonClient, projectId: string, document: EditorDocument, edit: EndedEdit, content: string): Promise<void> {
  try {
    await client.replaceEditorDocument(projectId, document.id, {
      history_vector: null, session_id: edit.sessionId || null, operation_id: edit.operationId, client_id: clientIdentity(),
      expected_revision: document.revision, content, eol: document.eol, mixed_eol: document.mixed_eol,
    });
  } catch (error) {
    // Another pass or window already brought this edit to the document.
    if (!isApiErrorCode(error, [API_ERROR_CODE.IDEMPOTENCY_CONFLICT])) throw error;
  }
}

/**
 * Brings the edits of an ended document to the document on its path. Where one does
 * not fit, an open tab gets it one undo away, as when the host refuses an edit there.
 * Returns false while the edits have to stay stored because neither was possible.
 */
export async function carryEndedEdits(client: LycaonClient, projectId: string, records: OutboxRecord[],
  open: OpenDocuments): Promise<boolean> {
  const edits = endedEdits(records);
  if (!edits) return false;
  for (const edit of edits) {
    if (edit.typed === edit.base) continue;
    const document = await openSuccessor(client, projectId, edit.file, open.at(edit.file));
    if (!document) return false;
    try {
      if ((document.branch_id ?? "") !== (edit.file.branch_id ?? "")) return false;
      const { text } = decodeDocumentState(document);
      const content = fitted(edit, text);
      if (content !== undefined) {
        if (content !== text) await deliver(client, projectId, document, edit, content);
        continue;
      }
      const replica = open.replica(document.id);
      if (!replica) return false;
      await replica.setAside(edit.typed);
    } finally {
      if (!open.replica(document.id)) {
        void client.leaveEditorDocument(projectId, document.id, { client_id: clientIdentity(), incarnation: crypto.randomUUID() }).catch(() => undefined);
        refreshFileDocumentRetention(projectId);
      }
    }
  }
  return true;
}
