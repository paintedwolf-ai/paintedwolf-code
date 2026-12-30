import * as Y from "yjs";
import { LycaonApiError } from "../../api/http.ts";
import { isApiErrorCodeDocumentTooLarge } from "../../api/vocab-groups.generated.ts";
import type { EditorDocument, EditorReplicaFrame, RetainedReplica } from "../../api/types.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { decodeUpdate, encodeUpdate, type OutboxRecord, type PendingDocumentUpdate, type ReplicaCheckpoint } from "./document-outbox.ts";

export const REMOTE = Symbol("accepted document update");
export const HUMAN_COMMAND = Symbol("accepted human document command");
/** This window's own preserved edits, replayed into undo history after an interruption. */
export const RECOVERED_LOCAL = Symbol("recovered local document update");
export const LOCAL = Symbol("local document command");
export const SEND_DELAY_MS = 40;
/** Undo history is captured once typing pauses; text durability never waits for it. */
export const CHECKPOINT_IDLE_MS = 2000;
/** Un-checkpointed update bytes that force a checkpoint at the next preservation. */
export const CHECKPOINT_BYTES = 4 * 1024 * 1024;
export const MAX_PENDING_ENCODED_BYTES = 16 * 1024 * 1024;
export const EPOCH_REFUSAL = "The document started a new history on the host, so your unsynchronized edits were set aside. Undo restores them.";

export function refusalMessage(error: LycaonApiError, count: number): string {
  const edits = count === 1 ? "edit" : `${count} edits`;
  if (isApiErrorCodeDocumentTooLarge(error.code)) {
    return `The host refused your last ${edits}: the file would exceed the 4 MiB editor limit. Undo restores the refused text.`;
  }
  if (error.code === API_ERROR_CODE.EDITOR_DOCUMENT_NOT_FOUND) {
    return `The host no longer has this document, so your last ${edits} could not be delivered. Undo restores the text.`;
  }
  return `The host refused your last ${edits} (${error.message}). Undo restores the refused text.`;
}

export type ReplicaStatus = "preserving" | "pending" | "accepted" | "error";
/** The chat focused while typing; the host records that chat's turn when it accepts the text. */
export type DocumentAuthorContext = { sessionId: string };

/** Completes a projected frame from its checkpoint and shares the decoded state with the replica. */
export function decodeDocumentState(document: EditorDocument, base?: ReplicaCheckpoint): { confirmed: Y.Doc; text: string } {
  const confirmed = new Y.Doc();
  if (base && base.documentId === document.id && base.epoch === document.epoch) Y.applyUpdate(confirmed, decodeUpdate(base.synchronized ? base.state : base.confirmed.crdt_update), REMOTE);
  Y.applyUpdate(confirmed, decodeUpdate(document.crdt_update), REMOTE);
  return { confirmed, text: confirmed.getText("text").toString() };
}

/** A synchronized checkpoint lets the host return only the missing state. */
export function retainedCheckpointIdentity(checkpoint: ReplicaCheckpoint): RetainedReplica | undefined {
  if (!checkpoint.synchronized) return undefined;
  return { document_id: checkpoint.documentId, epoch: checkpoint.epoch,
    state_vector: encodeUpdate(Y.encodeStateVectorFromUpdate(decodeUpdate(checkpoint.state))), base_sha256: "" };
}

export function estimateReplicaBytes(params: {
  savedBaseLength: number;
  textLength: number;
  historyBytes: number;
  historyLines: number;
  checkpointBytes: number;
  records: Iterable<PendingDocumentUpdate>;
}): number {
  let pendingBytes = 0;
  for (const record of params.records) {
    pendingBytes += record.update.length * 2;
  }
  return 65536 + params.savedBaseLength * 2 + params.textLength * 12 + params.historyBytes + params.historyLines * 16 + params.checkpointBytes + pendingBytes;
}

export function selectForeignOutboxRemovals(
  stored: OutboxRecord[],
  clientId: string,
  retiredRecords: ReadonlyMap<string, PendingDocumentUpdate>,
  activeRecords: ReadonlyMap<string, PendingDocumentUpdate>,
): OutboxRecord[] {
  const removals: OutboxRecord[] = [];
  for (const record of stored) {
    if (record.kind === "checkpoint" && record.clientId !== clientId) {
      removals.push(record);
    } else if (
      record.kind === "update" &&
      !record.acknowledged &&
      record.clientId !== clientId &&
      !retiredRecords.has(record.operationId) &&
      !activeRecords.has(record.operationId)
    ) {
      removals.push(record);
    }
  }
  return removals;
}

export function normalizeAcceptedDocument(
  confirmedSnapshot: EditorDocument,
  frame: EditorDocument | EditorReplicaFrame,
): EditorDocument {
  const acceptedFrame: EditorDocument = { ...confirmedSnapshot, ...frame };
  const { base_content: _base, command_history: _command, ...metadata } = acceptedFrame;
  return { ...confirmedSnapshot, ...metadata, crdt_update: "", state_vector: "" };
}

export function clearReplicaTimers(timers: {
  preservation?: ReturnType<typeof setTimeout>;
  send?: ReturnType<typeof setTimeout>;
  checkpoint?: ReturnType<typeof setTimeout>;
  presence?: ReturnType<typeof setTimeout>;
  recovery?: ReturnType<typeof setTimeout>;
  heartbeat?: ReturnType<typeof setInterval>;
}): void {
  clearTimeout(timers.preservation);
  clearTimeout(timers.send);
  clearTimeout(timers.checkpoint);
  clearTimeout(timers.presence);
  clearTimeout(timers.recovery);
  clearInterval(timers.heartbeat);
}

export function buildRefusalCommitPlan(params: {
  replicaId?: number;
  checkpoint?: ReplicaCheckpoint;
  retired: PendingDocumentUpdate[];
  foreignRemovals: OutboxRecord[];
  captureCheckpoint: () => ReplicaCheckpoint;
  historyRevision: number;
  checkpointBytes: number;
  sequence: number;
  outboxAddress: { documentId: string; projectId: string; rootId: string; fileId: string; path: string };
  clientId: string;
}) {
  const replacement = params.replicaId && (params.checkpoint || params.retired.length || params.foreignRemovals.length)
    ? { checkpoint: params.captureCheckpoint(), revision: params.historyRevision, bytes: params.checkpointBytes, sequence: params.sequence }
    : undefined;
  const writes = replacement ? [replacement.checkpoint] : [];
  const removals: OutboxRecord[] = [
    ...params.retired,
    ...params.foreignRemovals,
    ...(!replacement && params.checkpoint ? [params.checkpoint] : []),
  ];
  const retention = !replacement && params.checkpoint
    ? { document: params.outboxAddress, clientId: params.clientId, retained: false }
    : undefined;
  return { replacement, writes, removals, retention };
}
